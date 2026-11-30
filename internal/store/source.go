package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/zzjcool/anotify/internal/sourcespec"
)

// 源的种类（source.md §1）：注册表里有什么就是什么，本期只有三个内置项。
//
// kind 是开放集合，判定一律走 sourcespec.IsKind（查表），不写「不是这三个就拒」。
const (
	SourceKindCron    = sourcespec.KindCron
	SourceKindWebhook = sourcespec.KindWebhook
	SourceKindManual  = sourcespec.KindManual
	SourceKindPoll    = sourcespec.KindPoll
)

// SourceKinds 返回全部合法种类（拷贝；供校验与前端下拉复用）。
func SourceKinds() []string { return sourcespec.Kinds() }

func IsValidSourceKind(k string) bool { return sourcespec.IsKind(k) }

// 源相关的哨兵错误。前两个别名到 sourcespec 的同名错误：校验只有一份实现，
// `errors.Is` 在两侧都能命中（handler 不必为了判错误而 import 两个包）。
var (
	ErrInvalidSourceKind   = sourcespec.ErrInvalidKind
	ErrInvalidSourceConfig = sourcespec.ErrInvalidConfig
)

var (
	// ErrSourceNotFound 表示源不存在（也覆盖「hook token 找不到 / 源已停用」，不区分）。
	ErrSourceNotFound = errors.New("source not found")
	// ErrSourceNameTaken 表示命名空间内重名。
	ErrSourceNameTaken = errors.New("source name already used")
	// ErrSourceKindImmutable 表示试图改 kind（换语义只能删了重建）。
	ErrSourceKindImmutable = errors.New("source_kind_immutable")
	// ErrSourceNameImmutable 表示试图改名（换名等于断掉入口边，只能删了重建）。
	ErrSourceNameImmutable = errors.New("source_name_immutable")
	// ErrSourceTargetInvalid 表示 targets 里的能力引用**不成立**：形状没写错，但指向的
	// 名字/版本在本命名空间内解析不到。是调用方输入错误（server 翻 400），文案必须点名
	// 那个引用；形状错（不查库就能判）归 ErrInvalidSourceConfig。裸 error（没包本哨兵）
	// 会落 server 的 default 500，把参数问题报成服务端故障，所以引用解析失败必须包它。
	ErrSourceTargetInvalid = errors.New("invalid source target")
)

// 写路径的错误前缀：既是日志定位信息，也是 server 错误投影要剪掉的串。
//
// 做成常量而不是各写各的字面量：剪裁表手抄过它们，改一个空格（`create source:`）就静默失配、
// 用户重新看到前缀而测试仍绿（#644 第 4 条）；`source_write_prefix_test.go` 反向枚举真实包装串。
const (
	SourceWritePrefixCreate = "create source: "
	SourceWritePrefixUpdate = "update source: "
	SourceWritePrefixDelete = "delete source: "
	SourceWritePrefixInsert = "insert source: "
)

// SourceWritePrefixes 是写路径前缀全量表（server 的 `sourceConfigMessage` 按它剪裁）：新增前缀必须同时加进这里。
var SourceWritePrefixes = []string{
	SourceWritePrefixCreate,
	SourceWritePrefixUpdate,
	SourceWritePrefixDelete,
	SourceWritePrefixInsert,
}

// Source 是一个「源」实例：事件的入口。
//
// 它**不是能力**：能力由节点声明、中枢派任务给它；源自己产生事件、不干活。
// Targets 是入口边的原始事实（`sources.targets` 列），edges 是它的派生投影
// （`from_is_source=1, from_ref=<源名>`）——两者在同一事务里一起写。
type Source struct {
	ID          string `json:"id"`
	NamespaceID string `json:"namespaceId"`
	// DisplayName is optional presentation metadata, independent of config and identity.
	DisplayName string `json:"displayName"`
	// Name 是命名空间内唯一的源名，也是事件的 source（入口边左端）——创建后不可改。
	Name   string          `json:"name"`
	Kind   string          `json:"kind"`
	Config json.RawMessage `json:"config"`
	// Targets 是出口声明：能力引用 + 参数模板（source.md §4）。多行 = 扇出。
	Targets []sourcespec.Target `json:"targets"`
	Enabled bool                `json:"enabled"`
	// LastFiredAt 每次被接受的投递都写（kind=poll 只在成功轮写）；NextFireAt 只有 cron 与 poll 有。
	LastFiredAt *int64 `json:"lastFiredAt"`
	NextFireAt  *int64 `json:"nextFireAt"`
	// 以下五个是 kind=poll 的轮询状态（#532），只有 Poller 写它们。
	PollCursor          string `json:"-"`
	LastPollAt          *int64 `json:"-"`
	ConsecutiveFailures int    `json:"-"`
	SkippedOverlaps     int    `json:"-"`
	LastError           string `json:"-"`
	// InstalledFrom 是首次安装来源（安装回执 id；空 = 手建，复用不覆盖）。
	InstalledFrom string `json:"installedFrom"`
	// ResourceVersion 是写并发令牌（CAS），与内容版本无关。
	ResourceVersion int64 `json:"resourceVersion"`
	CreatedAt       int64 `json:"createdAt"`
}

// sourceColumns 是统一的列顺序，scanSource 依赖它。
const sourceColumns = `id, namespace_id, name, display_name, kind, config, targets, enabled,
	last_fired_at, next_fire_at, installed_from, resource_version, created_at,
	poll_cursor, last_poll_at, consecutive_failures, skipped_overlaps, last_error`

func scanSource(rows scanner) (*Source, error) {
	var (
		s       Source
		cfg     string
		targets string
		enabled int
		last    sql.NullInt64
		next    sql.NullInt64
		polled  sql.NullInt64
	)
	if err := rows.Scan(&s.ID, &s.NamespaceID, &s.Name, &s.DisplayName, &s.Kind, &cfg, &targets, &enabled,
		&last, &next, &s.InstalledFrom, &s.ResourceVersion, &s.CreatedAt,
		&s.PollCursor, &polled, &s.ConsecutiveFailures, &s.SkippedOverlaps, &s.LastError); err != nil {
		return nil, fmt.Errorf("scan source: %w", err)
	}
	if polled.Valid {
		v := polled.Int64
		s.LastPollAt = &v
	}
	s.Config = json.RawMessage(cfg)
	if len(s.Config) == 0 {
		s.Config = json.RawMessage("{}")
	}
	s.Targets = []sourcespec.Target{}
	if trimmed := strings.TrimSpace(targets); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &s.Targets); err != nil {
			return nil, fmt.Errorf("decode source targets: %w", err)
		}
	}
	if s.Targets == nil {
		s.Targets = []sourcespec.Target{}
	}
	s.Enabled = enabled != 0
	if last.Valid {
		v := last.Int64
		s.LastFiredAt = &v
	}
	if next.Valid {
		v := next.Int64
		s.NextFireAt = &v
	}
	return &s, nil
}

// NewSourceToken 生成 webhook 的路径 token：src_<base64url(16B)>。
//
// 用随机串而不是自增 ID：URL 一旦泄漏就等于开放写入口，必须不可枚举、
// 且能通过「重新生成」立刻失效。
func NewSourceToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate source token: %w", err)
	}
	return "src_" + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// CreateSource 建一个源：写 sources 行 + 同事务重建入口边。校验全部在开事务之前
// （命名空间/名字/kind → config 归一化 → targets 语法与同命名空间解析），坏输入不留半成品；
// **空 targets 合法**（先建入口再接能力，触发时留一条 no_target 剪枝痕）。
func (d *DB) CreateSource(ctx context.Context, s *Source) error {
	if s == nil {
		return fmt.Errorf(SourceWritePrefixCreate + "nil")
	}
	if s.NamespaceID == "" || s.NamespaceID == AllNamespaces {
		return ErrNamespaceRequired
	}
	if err := sourcespec.ValidateName(s.Name); err != nil {
		return fmt.Errorf(SourceWritePrefixCreate+"%w", err)
	}
	secret := pollSecretOf(s.Kind, s.Config)
	cfg, err := d.prepareSourceConfig(s.Kind, s.Config)
	if err != nil {
		return fmt.Errorf(SourceWritePrefixCreate+"%w", err)
	}
	s.Config = cfg
	if err := resolveSourceSecretOn(ctx, d, s.NamespaceID, s.Kind, cfg, secret); err != nil {
		return fmt.Errorf(SourceWritePrefixCreate+"%w", err)
	}
	if err := d.checkSourceTargets(ctx, s); err != nil {
		return fmt.Errorf(SourceWritePrefixCreate+"%w", err)
	}
	if s.ID == "" {
		s.ID = NewSourceID()
	}
	if s.CreatedAt == 0 {
		s.CreatedAt = Now()
	}
	if s.ResourceVersion <= 0 {
		s.ResourceVersion = 1
	}
	nextFire, err := sourceNextFire(s, s.CreatedAt)
	if err != nil {
		return fmt.Errorf(SourceWritePrefixCreate+"%w", err)
	}
	s.NextFireAt = nextFire

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf(SourceWritePrefixCreate+"begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertSourceOn(ctx, txExec{tx: tx}, s); err != nil {
		return fmt.Errorf(SourceWritePrefixCreate+"%w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf(SourceWritePrefixCreate+"commit: %w", err)
	}
	return nil
}

// insertSourceOn 落一行源 + 同事务重建入口边（CreateSource 与 Playbook 安装共用）；
// 唯一冲突 → ErrSourceNameTaken，调用方负责校验、归一化与 next_fire_at。
func insertSourceOn(ctx context.Context, ex queryExec, s *Source) error {
	// poll 的 write-only secret 不许落进 config（归一化会丢掉它）：装在插入点上，playbook 安装也走这条路。
	if s.Kind == SourceKindPoll {
		secret := pollSecretOf(s.Kind, s.Config)
		cfg, err := sourcespec.NormalizeConfig(s.Kind, s.Config)
		if err != nil {
			return fmt.Errorf(SourceWritePrefixInsert+"%w", err)
		}
		if err := resolveSourceSecretOn(ctx, ex, s.NamespaceID, s.Kind, cfg, secret); err != nil {
			return fmt.Errorf(SourceWritePrefixInsert+"%w", err)
		}
		s.Config = cfg
	}
	targetsJSON, err := json.Marshal(s.Targets)
	if err != nil {
		return fmt.Errorf("marshal targets: %w", err)
	}
	if _, err := ex.execContext(ctx,
		`INSERT INTO sources (`+sourceColumns+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.ID, s.NamespaceID, s.Name, s.DisplayName, s.Kind, string(s.Config), string(targetsJSON),
		boolToInt(s.Enabled), nil, nullableUnix(s.NextFireAt), s.InstalledFrom, s.ResourceVersion,
		s.CreatedAt, s.PollCursor, nullableUnix(s.LastPollAt), s.ConsecutiveFailures,
		s.SkippedOverlaps, s.LastError); err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: %q", ErrSourceNameTaken, s.Name)
		}
		return fmt.Errorf(SourceWritePrefixInsert+"%w", err)
	}
	if err := replaceSourceEdgesOn(ctx, ex, s.NamespaceID, s.Name, targetRefs(s)); err != nil {
		return err
	}
	return nil
}

// prepareSourceConfig 归一化 config，并在需要时生成 webhook token（一次性的创建期副作用：
// 之后的 PATCH 不会再生成，MergeConfig 保住旧值，所以 URL 不会因为改配置而换掉）。
func (d *DB) prepareSourceConfig(kind string, raw json.RawMessage) (json.RawMessage, error) {
	cfg, err := sourcespec.NormalizeConfig(kind, raw)
	if err != nil {
		return nil, err
	}
	if kind != SourceKindWebhook {
		return cfg, nil
	}
	if sourcespec.ParseConfig(kind, cfg).Token != "" {
		return cfg, nil
	}
	token, err := NewSourceToken()
	if err != nil {
		return nil, err
	}
	fields := map[string]any{}
	if len(cfg) > 0 {
		if err := json.Unmarshal(cfg, &fields); err != nil {
			return nil, fmt.Errorf("%w: config 必须是 JSON 对象", ErrInvalidSourceConfig)
		}
	}
	fields["token"] = token
	withToken, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf(SourceWritePrefixCreate+"marshal config: %w", err)
	}
	return sourcespec.NormalizeConfig(kind, withToken)
}

// checkSourceTargets 校验 targets 并保证每个引用在**同命名空间**内可解析（跨 ns 一律报错：
// 静默会让人以为配置生效了，而事件永远派不出去）；引用原样保留，不做版本替换。
func (d *DB) checkSourceTargets(ctx context.Context, s *Source) error {
	return checkSourceTargetsOn(ctx, d, s)
}

func checkSourceTargetsOn(ctx context.Context, ex queryExec, s *Source) error {
	if err := sourcespec.ValidateTargets(s.Targets); err != nil {
		return err
	}
	for i, t := range s.Targets {
		ref := strings.TrimSpace(t.Capability)
		capability, err := resolveRefOn(ctx, ex, s.NamespaceID, ref)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return fmt.Errorf("%w: 出口能力 %s 不存在（targets 引用必须在本命名空间内可解析）", ErrSourceTargetInvalid, ref)
			}
			// 查库失败等真故障原样上抛：它不该被当成「引用写错了」。
			return fmt.Errorf("出口能力 %s: %w", ref, err)
		}
		// #522：动作能力必须 ∈ 该能力的 spec.next（要读能力行，只能在这里判）。
		if causes := outcomesNotDeclared(t.Outcomes, capability.Spec.Next, capability.Name, i); len(causes) > 0 {
			return &sourcespec.CausesError{Causes: causes}
		}
	}
	return nil
}

func outcomesNotDeclared(outcomes map[string][]sourcespec.OutcomeAction, next []string, routerName string, targetIndex int) []sourcespec.Cause {
	if len(outcomes) == 0 {
		return nil
	}
	causes := []sourcespec.Cause{}
	names := make([]string, 0, len(outcomes))
	for name := range outcomes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for j, action := range outcomes[name] {
			if _, ok := sourcespec.DeclaredRef(next, action.Capability); ok {
				continue
			}
			causes = append(causes, sourcespec.Cause{
				Field:   fmt.Sprintf("targets[%d].outcomes.%s[%d].capability", targetIndex, name, j),
				Reason:  sourcespec.CauseReasonValueInvalid,
				Message: fmt.Sprintf("%q 不在出口能力 %s 的 spec.next 里（已声明：%v）", action.Capability, routerName, next),
			})
		}
	}
	return causes
}

func targetRefs(s *Source) []string {
	refs := make([]string, 0, len(s.Targets))
	for _, t := range s.Targets {
		if ref := strings.TrimSpace(t.Capability); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}

// sourceNextFire 算 cron / poll 源的下次触发时刻（建源时就算好，否则要等下次重启才被调度）。
func sourceNextFire(s *Source, after int64) (*int64, error) {
	if !s.Enabled {
		return nil, nil
	}
	var (
		t   time.Time
		err error
	)
	switch s.Kind {
	case SourceKindCron:
		t, err = sourcespec.NextCronTime(s.Config, time.Unix(after, 0))
	case SourceKindPoll:
		t, err = sourcespec.NextPollTime(s.Config, time.Unix(after, 0))
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.IsZero() {
		// 表达式永不成立（如 2 月 30 日）：不排期，但建源仍然成功——
		// 调度器看到 nil 就知道这条永远不会自己触发。
		return nil, nil
	}
	unix := t.Unix()
	return &unix, nil
}

func nullableUnix(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// ListSources 列出命名空间内的全部源（按创建时间倒序）；空列表返回 []。
func (d *DB) ListSources(ctx context.Context, namespaceID string) ([]*Source, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+sourceColumns+` FROM sources WHERE namespace_id = ? ORDER BY created_at DESC, id DESC`,
		namespaceID)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	defer rows.Close()
	out := []*Source{}
	for rows.Next() {
		s, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListSourcesPage 是 ListSources 的 keyset 分页版（#377）：同一排序
// (created_at DESC, id DESC)。`afterAt`/`afterID` 是上一页最后一行的位置，
// `afterID == ""` 表示第一页。
//
// 只比较排序键，不做 OFFSET：跨页插入/删除不会让同一行出现两次或被跳过；
// 同秒批量创建的源靠 id 破平局（created_at 相同的行不会在页边界抖动）。
func (d *DB) ListSourcesPage(ctx context.Context, namespaceID string, afterAt int64, afterID string, limit int) ([]*Source, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	query := `SELECT ` + sourceColumns + ` FROM sources WHERE namespace_id = ?`
	args := []any{namespaceID}
	if afterID != "" {
		query += ` AND (created_at < ? OR (created_at = ? AND id < ?))`
		args = append(args, afterAt, afterAt, afterID)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, normalizePageLimit(limit))
	rows, err := d.cachedQueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sources page: %w", err)
	}
	defer rows.Close()
	out := []*Source{}
	for rows.Next() {
		s, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (d *DB) GetSource(ctx context.Context, namespaceID, id string) (*Source, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+sourceColumns+` FROM sources WHERE namespace_id = ? AND id = ?`, namespaceID, id)
	if err != nil {
		return nil, fmt.Errorf("get source: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("get source: %w", err)
		}
		return nil, ErrSourceNotFound
	}
	return scanSource(rows)
}

// 入口边的左端是**源名**（没有 source_id 可 join），所以按名字取是触发路径的常态。
func (d *DB) GetSourceByName(ctx context.Context, namespaceID, name string) (*Source, error) {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return nil, ErrNamespaceRequired
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+sourceColumns+` FROM sources WHERE namespace_id = ? AND name = ?`, namespaceID, name)
	if err != nil {
		return nil, fmt.Errorf("get source by name: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("get source by name: %w", err)
		}
		return nil, ErrSourceNotFound
	}
	return scanSource(rows)
}

// LookupHook 按 webhook token 找源（外部 POST 进来时用）。
//
// **停用的源返回 ErrSourceNotFound，不区分「token 不存在」与「源已停用」**：
// 状态码差异会变成探测 token 是否有效的旁路（source.md §5）。
func (d *DB) LookupHook(ctx context.Context, token string) (*Source, error) {
	if strings.TrimSpace(token) == "" {
		return nil, ErrSourceNotFound
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+sourceColumns+`
		   FROM sources
		  WHERE kind = ? AND enabled = 1
		    AND json_extract(config, '$.token') = ?`,
		SourceKindWebhook, token)
	if err != nil {
		return nil, fmt.Errorf("lookup hook: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("lookup hook: %w", err)
		}
		return nil, ErrSourceNotFound
	}
	return scanSource(rows)
}

// UpdateSource 更新可改字段（config / enabled / targets），kind 与 name 不可改。
//
// s.Config 按 **PATCH 语义**解释：webhook 的 token/secret 省略 = 保留已有
// （GET 从不回显它们，客户端没有旧值可发），其余字段省略即缺省/清空。
//
// targets 变更与入口边重建在同一个事务里：投影永远跟着声明走，
// 「改了 targets 但边还是旧的」这个形状不会出现。
func (d *DB) UpdateSource(ctx context.Context, s *Source) error {
	if s == nil || s.ID == "" {
		return fmt.Errorf(SourceWritePrefixUpdate + "missing id")
	}
	if s.NamespaceID == "" || s.NamespaceID == AllNamespaces {
		return ErrNamespaceRequired
	}
	if s.ResourceVersion <= 0 {
		return ErrResourceVersionRequired
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf(SourceWritePrefixUpdate+"begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}
	cur, err := getSourceByIDOn(ctx, ex, s.NamespaceID, s.ID)
	if err != nil {
		return err
	}
	if err := checkResourceRevision(s.ResourceVersion, cur.ID, cur.ResourceVersion); err != nil {
		return err
	}
	updated := *s
	if err := d.updateSourceOn(ctx, ex, cur, &updated, true); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf(SourceWritePrefixUpdate+"commit: %w", err)
	}
	*s = updated
	return nil
}

func getSourceByIDOn(ctx context.Context, ex queryExec, ns, id string) (*Source, error) {
	s, err := scanSource(ex.queryRowContext(ctx, "SELECT "+sourceColumns+" FROM sources WHERE namespace_id = ? AND id = ?", ns, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSourceNotFound
	}
	return s, err
}

// updateSourceOn runs only after the same transaction has checked identity and revision.
func (d *DB) updateSourceOn(ctx context.Context, ex queryExec, cur, s *Source, targetsChanged bool) error {
	if s.Kind == "" {
		s.Kind = cur.Kind
	}
	if s.Kind != cur.Kind {
		return ErrSourceKindImmutable
	}
	name := strings.TrimSpace(s.Name)
	if name == "" {
		name = cur.Name
	}
	if name != cur.Name {
		return ErrSourceNameImmutable
	}
	// Omission is a metadata-only update: preserve the exact stored configuration,
	// including optional payload/sample fields and credentials.
	cfg := cur.Config
	secret := pollSecretOf(cur.Kind, s.Config)
	var err error
	if s.Config != nil {
		cfg, err = sourcespec.MergeConfig(cur.Kind, cur.Config, s.Config)
		if err != nil {
			return fmt.Errorf(SourceWritePrefixUpdate+"%w", err)
		}
	}
	if err := resolveSourceSecretOn(ctx, ex, cur.NamespaceID, cur.Kind, cfg, secret); err != nil {
		return fmt.Errorf(SourceWritePrefixUpdate+"%w", err)
	}
	if cur.Kind == SourceKindWebhook && sourcespec.ParseConfig(cur.Kind, cfg).Token == "" {
		cfg, err = d.prepareSourceConfig(cur.Kind, cfg)
		if err != nil {
			return err
		}
	}
	s.Config = cfg
	// Omitted targets preserve the projection; an explicit empty slice clears it.
	if s.Targets == nil {
		s.Targets = cur.Targets
	}
	// Existing incoming declarations may be dangling after capability deletion.
	// Only a client target replacement needs live resolution; metadata/config do not rewrite intent.
	if targetsChanged {
		if err := checkSourceTargetsOn(ctx, ex, s); err != nil {
			return err
		}
	}
	// Cron scheduling facts change only with scheduling config/enabled, not display/targets.
	nextFire := cur.NextFireAt
	if !bytes.Equal(cfg, cur.Config) || s.Enabled != cur.Enabled {
		nextFire, err = sourceNextFire(s, Now())
		if err != nil {
			return err
		}
	}
	targetsJSON, err := json.Marshal(s.Targets)
	if err != nil {
		return fmt.Errorf(SourceWritePrefixUpdate+"marshal targets: %w", err)
	}
	res, err := ex.execContext(ctx,
		`UPDATE sources SET display_name = ?, config = ?, targets = ?, enabled = ?, next_fire_at = ?, resource_version = resource_version + 1
		 WHERE namespace_id = ? AND name = ? AND id = ? AND resource_version = ?`,
		s.DisplayName, string(cfg), string(targetsJSON), boolToInt(s.Enabled), nullableUnix(nextFire), cur.NamespaceID, cur.Name, cur.ID, cur.ResourceVersion)
	if err != nil {
		return fmt.Errorf(SourceWritePrefixUpdate+"%w", err)
	}
	if err := requireCASRow(res, cur.ID, cur.ResourceVersion); err != nil {
		return err
	}
	if err := replaceSourceEdgesOn(ctx, ex, cur.NamespaceID, cur.Name, targetRefs(s)); err != nil {
		return err
	}
	s.ID, s.NamespaceID, s.Name = cur.ID, cur.NamespaceID, cur.Name
	s.InstalledFrom, s.CreatedAt, s.LastFiredAt = cur.InstalledFrom, cur.CreatedAt, cur.LastFiredAt
	s.ResourceVersion, s.NextFireAt = cur.ResourceVersion+1, nextFire
	s.PollCursor, s.LastPollAt = cur.PollCursor, cur.LastPollAt
	s.ConsecutiveFailures, s.SkippedOverlaps, s.LastError = cur.ConsecutiveFailures, cur.SkippedOverlaps, cur.LastError
	return nil
}

// DeleteSource is the immutable-ID CAS entry; HTTP name paths use DeleteSourceByName.
func (d *DB) DeleteSource(ctx context.Context, namespaceID, id string, expectedRV int64) error {
	if namespaceID == "" || namespaceID == AllNamespaces {
		return ErrNamespaceRequired
	}
	if expectedRV <= 0 {
		return ErrResourceVersionRequired
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf(SourceWritePrefixDelete+"begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ex := txExec{tx: tx}
	cur, err := getSourceByIDOn(ctx, ex, namespaceID, id)
	if err != nil {
		return err
	}
	if err := checkResourceRevision(expectedRV, cur.ID, cur.ResourceVersion); err != nil {
		return err
	}
	if err := deleteSourceOn(ctx, ex, cur); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf(SourceWritePrefixDelete+"commit: %w", err)
	}
	return nil
}

func deleteSourceOn(ctx context.Context, ex queryExec, cur *Source) error {
	res, err := ex.execContext(ctx, `DELETE FROM sources WHERE namespace_id = ? AND name = ? AND id = ? AND resource_version = ?`,
		cur.NamespaceID, cur.Name, cur.ID, cur.ResourceVersion)
	if err != nil {
		return fmt.Errorf(SourceWritePrefixDelete+"%w", err)
	}
	if err := requireCASRow(res, cur.ID, cur.ResourceVersion); err != nil {
		return err
	}
	_, err = ex.execContext(ctx, `DELETE FROM edges WHERE namespace_id = ? AND from_is_source = 1 AND from_ref = ?`, cur.NamespaceID, cur.Name)
	if err != nil {
		return fmt.Errorf(SourceWritePrefixDelete+"clear projection: %w", err)
	}
	return nil
}

// ListDueSources 取出「到点该触发」的 cron 源（跨命名空间，调度器用）。
//
// now 由调用方传入（便于测试注入）；只取 enabled=1 且 next_fire_at <= now 的。
func (d *DB) ListDueSources(ctx context.Context, now int64, limit int) ([]*Source, error) {
	return d.ListDueSourcesOfKind(ctx, SourceKindCron, now, limit)
}

// ListDueSourcesOfKind 是上一行的通用形态：cron 与 poll 各有调度循环，「谁到点了」只写一次。
func (d *DB) ListDueSourcesOfKind(ctx context.Context, kind string, now int64, limit int) ([]*Source, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.cachedQueryContext(ctx,
		`SELECT `+sourceColumns+`
		   FROM sources
		  WHERE kind = ? AND enabled = 1
		    AND next_fire_at IS NOT NULL AND next_fire_at <= ?
		  ORDER BY next_fire_at, id
		  LIMIT ?`, kind, now, limit)
	if err != nil {
		return nil, fmt.Errorf("list due sources: %w", err)
	}
	defer rows.Close()
	out := []*Source{}
	for rows.Next() {
		s, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// 用 nextFire 作参数而不是「从现在算」：调度器延迟醒来时，从「上次计划时刻」往后推才不会漏掉或堆积。
func (d *DB) MarkSourceFired(ctx context.Context, id string, firedAt, nextFire int64) error {
	if _, err := d.ExecContext(ctx,
		`UPDATE sources SET last_fired_at = ?, next_fire_at = ? WHERE id = ?`,
		firedAt, nextFire, id); err != nil {
		return fmt.Errorf("mark source fired: %w", err)
	}
	return nil
}

// PollOutcome 是一轮轮询的终局（Poll 是唯一写者）：Cursor / NextFireAt 只在 Success 时前进。
//
// KeepNextFire 是「立即拉取一次」（#555）的唯一差别：手动触发不改排期（失败退避也不写），游标 / lastPollAt / lastFiredAt / 失败计数与错误照常记。
type PollOutcome struct {
	Success      bool
	Cursor       string
	PolledAt     int64
	NextFire     int64
	KeepNextFire bool
	Failures     int
	Error        string
}

func (d *DB) MarkSourcePolled(ctx context.Context, id string, out PollOutcome) error {
	var (
		cursor  any
		firedAt any
		lastErr string
	)
	if out.Success {
		cursor, firedAt = out.Cursor, out.PolledAt
	} else {
		lastErr = out.Error
	}
	if _, err := d.ExecContext(ctx,
		`UPDATE sources
		    SET poll_cursor = COALESCE(?, poll_cursor), last_poll_at = ?, consecutive_failures = ?,
		        last_error = ?, next_fire_at = CASE WHEN ? THEN next_fire_at ELSE ? END,
		        last_fired_at = COALESCE(?, last_fired_at)
		  WHERE id = ?`,
		cursor, out.PolledAt, out.Failures, lastErr, out.KeepNextFire, out.NextFire, firedAt, id); err != nil {
		return fmt.Errorf("mark source polled: %w", err)
	}
	return nil
}

// ClaimSourcePollLease 抢一轮 poll 的跨进程租约：until 之前别人再抢会得到 false。
//
// 租约不参与排期（next_fire_at 不动），所以抢不到的那家仍会在 due 列表里看到这个源、
// 把这次提次记成 skipped_overlaps —— 重叠可见，而不是静默消失。租约写失败时调用方按
// “照旧跑”处理：在飞判定的第一道门仍是进程内 in-flight 集合。
func (d *DB) ClaimSourcePollLease(ctx context.Context, id string, now, until int64) (bool, error) {
	res, err := d.ExecContext(ctx,
		`UPDATE sources SET poll_lease_until = ?
		  WHERE id = ? AND enabled = 1 AND (poll_lease_until IS NULL OR poll_lease_until <= ?)`,
		until, id, now)
	if err != nil {
		return false, fmt.Errorf("claim source poll lease: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim source poll lease: %w", err)
	}
	return n == 1, nil
}

// ReleaseSourcePollLease 放掉本进程这一轮持有的租约：只有列上仍是 until 才清空。
// 过期后被别的实例合法抢到的新租约不会被旧的持有者清掉（#805）；返回 false 表示租约已经
// 不归本进程（过期或被改），此时什么都不改。
func (d *DB) ReleaseSourcePollLease(ctx context.Context, id string, until int64) (bool, error) {
	res, err := d.ExecContext(ctx,
		`UPDATE sources SET poll_lease_until = NULL WHERE id = ? AND poll_lease_until = ?`, id, until)
	if err != nil {
		return false, fmt.Errorf("release source poll lease: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("release source poll lease: %w", err)
	}
	return n == 1, nil
}

// RenewSourcePollLease 把本进程持有的租约从 until 续到 next：租期要盖住整轮（ingest 逐条入库
// 可能比分页抓取慢得多），只在续租成功时改写到期时刻，CAS 失败 = 租约已被别人抢到（#805）。
//
// 调用方要按**耗时**判断什么时候续（过半租期就续），不能按「每 N 条续一次」：一条 Ingest 的耗时
// 不可预估，N 条慢到超过租期就把锁让给了第二个实例（#805 review 第 2 轮）。
func (d *DB) RenewSourcePollLease(ctx context.Context, id string, until, next int64) (bool, error) {
	res, err := d.ExecContext(ctx,
		`UPDATE sources SET poll_lease_until = ? WHERE id = ? AND poll_lease_until = ?`, next, id, until)
	if err != nil {
		return false, fmt.Errorf("renew source poll lease: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("renew source poll lease: %w", err)
	}
	return n == 1, nil
}

func (d *DB) BumpSourceSkippedOverlaps(ctx context.Context, id string) error {
	if _, err := d.ExecContext(ctx,
		`UPDATE sources SET skipped_overlaps = skipped_overlaps + 1 WHERE id = ?`, id); err != nil {
		return fmt.Errorf("bump source skipped overlaps: %w", err)
	}
	return nil
}

// isUniqueViolation 判断是否唯一约束冲突（modernc.org/sqlite 的错误文本）。
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "UNIQUE constraint failed") || strings.Contains(s, "constraint failed: UNIQUE")
}

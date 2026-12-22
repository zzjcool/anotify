package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

// 命名空间作用域与授权（v4 资源路径口径）。
//
// v4 把命名空间放进路径（`/v1/namespaces/{namespace}/…`），所以「作用域从哪来」不再
// 需要 query/body 两种来源的兼容：路径段就是唯一来源，query `?namespace=` 只用于
// cluster 级读模型（`/v1/stats`、`/v1/console/events`）。
//
// # 一个必须显式处理的错位：路径里是 slug，store 里是 id
//
// `namespaces` 表有两列：`id`（不透明 `ns_<base62>`，所有事实表的 `namespace_id`
// 都引用它）与 `slug`（用户面稳定标识，URL 里用的就是它）。两者**永远不同值**，
// 所以 handler 拿到路径段后必须先解析成行，store 调用一律用 `ns.ID`，
// 响应 `metadata.namespace` 一律用 `ns.Slug`——混用会得到「创建成功但查不到」。
//
// 判据只有一份（越权与不存在的边界必须一致，否则同一个 id 在 A 端点 404、B 端点 403）：
//
//	未登录          → 401 Unauthorized
//	缺 ns           → 400 BadRequest
//	ns == "*"       → 400（路径）；`?namespace=*` 仅允许读端点且必须显式 allowAll
//	ns 不存在       → 404 NotFound
//
// 唯一收口是 store.AuthorizeNamespace：将来按 ns 分权限只改 store 一处，本文件形状不变。

// namespaceScope 解析路径 `{ns}` 并完成登录 + 存在性授权。
//
// 解析顺序：slug 优先，其次 id（id 兼容让「手写测试/CLI 传 ns_xxx」也能工作，
// 且不会与 slug 冲突——slug 正则不允许下划线，id 前缀是 `ns_`）。
func (d *serverDeps) namespaceScope(r *http.Request) (*store.Namespace, error) {
	return d.scopeFor(r.Context(), r.PathValue("ns"))
}

// authorizePathNamespace 是 namespaceScope 的「只要 store 用的 id」便捷版。
func (d *serverDeps) authorizePathNamespace(r *http.Request) (string, error) {
	ns, err := d.namespaceScope(r)
	if err != nil {
		return "", err
	}
	return ns.ID, nil
}

// authorizeQueryNamespace 解析 `?namespace=` 的单个命名空间（cluster 级读模型用），返回 store id。
func (d *serverDeps) authorizeQueryNamespace(r *http.Request) (string, error) {
	ns, err := d.scopeFor(r.Context(), r.URL.Query().Get("namespace"))
	if err != nil {
		return "", err
	}
	return ns.ID, nil
}

// #921：跨 ns 汇总的逐 ns 授权只有这一份，收紧命名空间权限只改 store.AuthorizeNamespace。
func (d *serverDeps) authorizedNamespaceIDs(ctx context.Context, raw string) ([]string, bool, error) {
	if p := principalFromContext(ctx); p != nil && p.Kind != PrincipalSession {
		if p.Kind == PrincipalExternal {
			return nil, false, errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
		}
		if strings.TrimSpace(raw) != store.AllNamespaces {
			ns, serr := d.scopeFor(ctx, raw)
			if serr != nil {
				return nil, false, serr
			}
			return []string{ns.ID}, false, nil
		}
		if p.Kind == PrincipalNodeServiceAccount {
			return nil, false, errStatus(http.StatusForbidden, reasonForbidden, "namespace * is not allowed for this principal")
		}
		all, lerr := d.DB.ListNamespaces(ctx)
		if lerr != nil {
			return nil, true, lerr
		}
		ids := make([]string, 0, len(all))
		for _, ns := range all {
			ids = append(ids, ns.ID)
		}
		return ids, true, nil
	}
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(raw) != store.AllNamespaces {
		ns, serr := d.scopeFor(ctx, raw)
		if serr != nil {
			return nil, false, serr
		}
		return []string{ns.ID}, false, nil
	}
	all, lerr := d.DB.ListNamespaces(ctx)
	if lerr != nil {
		return nil, true, lerr
	}
	ids := make([]string, 0, len(all))
	for _, ns := range all {
		ids = append(ids, ns.ID)
	}
	if aerr := d.DB.AuthorizeNamespaces(ctx, userID, ids); aerr != nil {
		return nil, true, aerr
	}
	return ids, true, nil
}

// resolveNamespaceForUser 是 ingress 入口用的「显式 userID」版本。
//
// 为什么要单独一个：API-key 投递入口的调用方身份是 key 的 owner（authn 解出来），
// 不经过会话中间件，所以 context 里没有 auth.UserIDFromContext 的值。判据仍然是
// 同一份（见 scopeFor），只是 userID 由调用方给。
func resolveNamespaceForUser(ctx context.Context, db *store.DB, userID, raw string) (*store.Namespace, error) {
	raw = strings.TrimSpace(raw)
	if userID == "" {
		return nil, store.ErrAuthRequired
	}
	// 这里必须用 store 的 sentinel 而不是 server 私有的 *apiError：调用方
	// （事件投递入口）只能映射 store 错误，否则一个「跨 ns 读 URL 被
	// 复用到投递」的调用会拿到 500 并污染服务端错误率（review N1 的回归）。
	if raw == "" {
		return nil, store.ErrNamespaceRequired
	}
	if raw == store.AllNamespaces {
		return nil, store.ErrNamespaceRequired
	}
	ns, err := namespaceBySlugOrIDOn(ctx, db, raw)
	if err != nil {
		return nil, err
	}
	if err := db.AuthorizeNamespace(ctx, userID, ns.ID); err != nil {
		return nil, err
	}
	return ns, nil
}

// scopeFor 是全文件唯一的判据实现。
func (d *serverDeps) scopeFor(ctx context.Context, raw string) (*store.Namespace, error) {
	raw = strings.TrimSpace(raw)
	if p := principalFromContext(ctx); p != nil && p.Kind != PrincipalSession {
		if p.Kind == PrincipalExternal {
			return nil, errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
		}
		if raw == "" {
			return nil, errStatus(http.StatusBadRequest, reasonBadRequest,
				"namespace is required（不回退默认命名空间）")
		}
		if raw == store.AllNamespaces {
			return nil, errStatus(http.StatusBadRequest, reasonBadRequest,
				"namespace * is only allowed for cross-namespace reads")
		}
		ns, err := d.namespaceBySlugOrID(ctx, raw)
		if err != nil {
			return nil, err
		}
		if p.Kind == PrincipalNodeServiceAccount && !principalAllowsResolvedNamespace(p, ns) {
			return nil, errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
		}
		if err := d.DB.AuthorizeNamespaceForNode(ctx, ns.ID); err != nil {
			return nil, err
		}
		if d.display != nil {
			d.display.put(ns.ID, ns.Slug)
		}
		return ns, nil
	}
	userID := auth.UserIDFromContext(ctx)
	if userID == "" {
		return nil, store.ErrAuthRequired
	}
	if raw == "" {
		return nil, errStatus(http.StatusBadRequest, reasonBadRequest,
			"namespace is required（不回退默认命名空间）")
	}
	if raw == store.AllNamespaces {
		return nil, errStatus(http.StatusBadRequest, reasonBadRequest,
			"namespace * is only allowed for cross-namespace reads")
	}
	ns, err := d.namespaceBySlugOrID(ctx, raw)
	if err != nil {
		return nil, err
	}
	if err := d.DB.AuthorizeNamespace(ctx, userID, ns.ID); err != nil {
		return nil, err
	}
	if d.display != nil {
		d.display.put(ns.ID, ns.Slug)
	}
	return ns, nil
}

// namespaceBySlugOrIDOn 是「slug 优先、兼容 id」的**唯一**解析实现。
//
// 两个入口（会话域 scopeFor 与 API-key 投递 resolveNamespaceForUser）都走它：
// 解析顺序只允许有一份，否则改动兼容规则时只改一半，症状就是「同一路径在投递入口
// 404、在资源域 200」（review N1/终审 minor#1 的同源风险）。
func namespaceBySlugOrIDOn(ctx context.Context, db *store.DB, raw string) (*store.Namespace, error) {
	if raw == "" || raw == store.AllNamespaces {
		return nil, store.ErrNamespaceNotFound
	}
	ns, err := db.GetNamespaceBySlug(ctx, raw)
	if err == nil {
		return ns, nil
	}
	if !errors.Is(err, store.ErrNamespaceNotFound) {
		return nil, err
	}
	ns, err = db.GetNamespace(ctx, raw)
	if errors.Is(err, store.ErrNamespaceNotFound) {
		return nil, store.ErrNamespaceNotFound
	}
	return ns, err
}

// namespaceBySlugOrID 按 slug（优先）或 id 查命名空间行。
//
// 只读身份列：命名空间解析在几乎每个资源域请求上，走单行主键/唯一索引查询
// （namespaceBySlugOrIDOn），不做缓存：增删是低频操作，缓存只会引入
// 「新建的 ns 立刻 404」这类难查的时序 bug。
func (d *serverDeps) namespaceBySlugOrID(ctx context.Context, raw string) (*store.Namespace, error) {
	return namespaceBySlugOrIDOn(ctx, d.DB, raw)
}

// nsDisplay 是 namespace id → slug 的一次性缓存（见 serverDeps.display 的注释）。
type nsDisplay struct {
	mu sync.RWMutex
	m  map[string]string
}

func (c *nsDisplay) get(id string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := c.m[id]
	return v, ok
}

func (c *nsDisplay) put(id, slug string) {
	if id == "" || slug == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]string, 8)
	}
	c.m[id] = slug
}

// namespaceDisplay 返回命名空间的对外名字（slug）。
//
// **响应 metadata.namespace 必须是它**，不是 store 的 `ns_` id：契约 §3.2 的
// metadata.namespace 是命名空间的名字，客户端拿它跟路径/自己的配置对齐；回一个
// 内部 id 会让「同一资源在列表里和在 URL 里叫两个名字」。
func (d *serverDeps) namespaceDisplay(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	if id == store.AllNamespaces {
		return store.AllNamespaces
	}
	if d != nil && d.display != nil {
		if slug, ok := d.display.get(id); ok {
			return slug
		}
	}
	ns, err := d.namespaceBySlugOrID(ctx, id)
	if err != nil || ns == nil {
		return id
	}
	if d != nil && d.display != nil {
		d.display.put(id, ns.Slug)
	}
	return ns.Slug
}

// requireUser 返回当前登录用户 id；未登录给 401。
func requireUser(ctx context.Context) (string, error) {
	if p := principalFromContext(ctx); p != nil {
		switch p.Kind {
		case PrincipalSession:
			if p.UserID != "" {
				return p.UserID, nil
			}
		case PrincipalLocal:
			if p.LocalUID != "" {
				return p.LocalUID, nil
			}
			return "local", nil
		case PrincipalNodeServiceAccount:
			if p.ServiceAccountID != "" {
				return p.ServiceAccountID, nil
			}
			if p.NodeID != "" {
				return p.NodeID, nil
			}
			return "node", nil
		default:
			return "", errStatus(http.StatusForbidden, reasonForbidden, auth.ErrForbidden.Error())
		}
	}
	userID := auth.UserIDFromContext(ctx)
	if userID == "" {
		return "", store.ErrAuthRequired
	}
	return userID, nil
}

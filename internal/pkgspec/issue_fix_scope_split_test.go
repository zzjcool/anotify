package pkgspec

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/artifact"
	"github.com/zzjcool/anotify/internal/protocol"
)

const triageSplitVerdict = `{"valid":true,"reason":"四页各有自己的 JS/CSS/守卫，拆开才做得完","area":"web","areas":"web","touchesShared":false,"scope":"split","split":[{"key":"a","title":"capabilities 行内条件胶囊","files":["capabilities.html"],"why":"独立页面"},{"key":"b","title":"node 已部署与双正常","files":["node.html","capability.html"],"why":"独立页面与脚本"},{"key":"c","title":"playbooks 与 task 文案","files":["playbooks.html","task.html"],"why":"独立页面"}]}`

func TestIssueFixTriageSplitFansOutThreeParts(t *testing.T) {
	run := runIssueFixTriage(t, map[string]string{"TRIAGE_VERDICT": triageSplitVerdict})
	if run.exit != 0 {
		t.Fatalf("scope=split 应正常扇出，triage 退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 3 {
		t.Fatalf("scope=split 应扇出 3 条 implement，实际 %d 条：%+v\n%s", len(run.emits), run.emits, run.output)
	}
	wantKeys := []string{"a", "b", "c"}
	wantTitles := []string{"capabilities 行内条件胶囊", "node 已部署与双正常", "playbooks 与 task 文案"}
	for i, emit := range run.emits {
		if emit.target != "anotify-implement-web" {
			t.Fatalf("第 %d 支目标 %q，期望 anotify-implement-web\n%s", i+1, emit.target, run.output)
		}
		if emit.id != "triage-split-"+wantKeys[i] {
			t.Fatalf("第 %d 支幂等 id %q，期望 triage-split-%s", i+1, emit.id, wantKeys[i])
		}
		if got, _ := emit.data["scope"].(string); got != wantKeys[i] {
			t.Fatalf("第 %d 支 scope=%q，期望 %q", i+1, got, wantKeys[i])
		}
		findings, _ := emit.data["findings"].(string)
		for _, want := range []string{wantKeys[i], wantTitles[i], "独立页面"} {
			if !strings.Contains(findings, want) {
				t.Fatalf("第 %d 支 findings=%q 缺 %q", i+1, findings, want)
			}
		}
		if round, _ := emit.data["round"].(float64); round != 1 {
			t.Fatalf("第 %d 支 round=%v，期望 1", i+1, emit.data["round"])
		}
		if areas, _ := emit.data["areas"].(string); areas != "web" {
			t.Fatalf("第 %d 支 areas=%q，期望 web", i+1, areas)
		}
	}
}

func TestIssueFixTriageSplitPartAreaOverride(t *testing.T) {
	verdict := `{"valid":true,"reason":"两块独立","area":"web","areas":"web","touchesShared":false,"scope":"split","split":[{"key":"a","area":"playbook","title":"playbook 侧","files":["x.yaml"],"why":"独立模块"},{"key":"b","title":"web 侧","files":["y.html"],"why":"独立页面"}]}`
	run := runIssueFixTriage(t, map[string]string{"TRIAGE_VERDICT": verdict})
	if run.exit != 0 {
		t.Fatalf("带 part.area 的 split 应正常扇出，退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 2 || run.emits[0].target != "anotify-implement-playbook" || run.emits[1].target != "anotify-implement-web" {
		t.Fatalf("part.area 覆写没有生效：%+v\n%s", run.emits, run.output)
	}
	if areas, _ := run.emits[0].data["areas"].(string); areas != "playbook" {
		t.Fatalf("part.area=playbook 时 areas=%q，期望 playbook（不能把整条 areas 灌给单模块支）", areas)
	}
	if shared, _ := run.emits[0].data["touchesShared"].(bool); shared {
		t.Fatal("单模块支的 touchesShared 应为 false")
	}
}

func TestIssueFixTriageSplitRejectsDuplicateKeys(t *testing.T) {
	verdict := `{"valid":true,"reason":"x","area":"web","areas":"web","touchesShared":false,"scope":"split","split":[{"key":"a","title":"一","files":["a.html"],"why":"w"},{"key":"a","title":"二","files":["b.html"],"why":"w"}]}`
	run := runIssueFixTriage(t, map[string]string{"TRIAGE_VERDICT": verdict})
	if run.exit != 1 {
		t.Fatalf("split 的 key 重复必须判失败（分支名会撞），退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "triage-failed" {
		t.Fatalf("重复 key 应 emit record(triage-failed)，实际 %+v\n%s", run.emits, run.output)
	}
	if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "重复") {
		t.Fatalf("findings 没说明重复：%q", findings)
	}
}

func TestIssueFixTriageSplitRejectsTooFewParts(t *testing.T) {
	verdict := `{"valid":true,"reason":"x","area":"web","areas":"web","touchesShared":false,"scope":"split","split":[{"key":"a","title":"一","files":["a.html"],"why":"w"}]}`
	run := runIssueFixTriage(t, map[string]string{"TRIAGE_VERDICT": verdict})
	if run.exit != 1 {
		t.Fatalf("scope=split 只有 1 条必须判失败，退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].id != "triage-failed" {
		t.Fatalf("只有 1 条时应 emit record(triage-failed)，实际 %+v", run.emits)
	}
	if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "只有 1 条") {
		t.Fatalf("findings 没说明 split 条数不足：%q", findings)
	}
}

func TestIssueFixTriageRejectsUnknownScope(t *testing.T) {
	verdict := `{"valid":true,"reason":"x","area":"web","areas":"web","touchesShared":false,"scope":"both"}`
	run := runIssueFixTriage(t, map[string]string{"TRIAGE_VERDICT": verdict})
	if run.exit != 1 {
		t.Fatalf("未知 scope 必须判失败，退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].id != "triage-failed" {
		t.Fatalf("未知 scope 应 emit record(triage-failed)，实际 %+v", run.emits)
	}
	if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "scope") {
		t.Fatalf("findings 没说明 scope 非法：%q", findings)
	}
}

func TestIssueFixTriageMissingScopeStaysSingle(t *testing.T) {
	verdict := `{"valid":true,"reason":"整层删除","area":"web","areas":"web","touchesShared":false}`
	run := runIssueFixTriage(t, map[string]string{"TRIAGE_VERDICT": verdict})
	if run.exit != 0 {
		t.Fatalf("旧裁决没有 scope 字段应按 single 走，退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-implement-web" || run.emits[0].id != "triage-implement" {
		t.Fatalf("缺省 scope 应只 emit 一条 implement，实际 %+v\n%s", run.emits, run.output)
	}
	if _, has := run.emits[0].data["scope"]; has {
		t.Fatalf("single 路径不该带 scope 参数：%+v", run.emits[0].data)
	}
}

func TestIssueFixTriageJoinDeclaresSubtreeAndRecordAcceptsJoin(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	var triage, record *artifact.Artifact
	for _, c := range res.Capabilities {
		switch c.Metadata.Name {
		case "anotify-triage":
			triage = c
		case "anotify-record":
			record = c
		}
	}
	if triage == nil || record == nil {
		t.Fatalf("缺 triage/record：%v %v", triage != nil, record != nil)
	}
	if triage.Spec.Join == nil {
		t.Fatal("triage 没有声明 spec.join：scope=split 扇出后没人等子树终态并派聚合 record")
	}
	if triage.Spec.Join.Policy != protocol.JoinPolicyAllSettled || triage.Spec.Join.Scope != "subtree" || triage.Spec.Join.To != "anotify-record" {
		t.Fatalf("triage.join=%+v，期望 all_settled / subtree / anotify-record", *triage.Spec.Join)
	}
	var schema struct {
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(record.Spec.Params, &schema); err != nil {
		t.Fatalf("record.params 不是 JSON: %v", err)
	}
	if _, ok := schema.Properties["join"]; !ok {
		t.Fatal("record.params 没声明 join：扇入派来的 {join} 参数会被剪掉")
	}
	for _, key := range schema.Required {
		if key == "repo" || key == "issue" {
			t.Fatalf("record.params.required 含 %q：join 聚合派发只带 join，会被 param_missing 剪掉", key)
		}
	}
	body := record.Spec.Run.Files[record.Spec.Run.Entrypoint]
	for _, want := range []string{"ANOTIFY_PARAM_JOIN", "join_count", "00-issue-", "01-pr-", "gh issue close", "gh issue comment"} {
		if !strings.Contains(body, want) {
			t.Fatalf("record 脚本缺 %q：join 聚合收尾没有落地", want)
		}
	}
}

func TestIssueFixTriagePromptCalibratesScope(t *testing.T) {
	body := issueFixScript(t, "-triage")
	for _, want := range []string{"#1224", "#1220", "scope=split", "scope=single", "各写各的逻辑", "split 至少 2 条"} {
		if !strings.Contains(body, want) {
			t.Fatalf("triage prompt 缺 %q：没有实测校准样本，agent 会按文件数乱拆", want)
		}
	}
}

func TestIssueFixImplementScopeBranchAndPRRef(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	checked := 0
	for _, c := range res.Capabilities {
		if !strings.Contains(c.Metadata.Name, "-implement-") {
			continue
		}
		checked++
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(c.Spec.Params, &schema); err != nil {
			t.Fatalf("%s.params 不是 JSON: %v", c.Metadata.Name, err)
		}
		if _, ok := schema.Properties["scope"]; !ok {
			t.Fatalf("%s.params 没声明 scope：triage 扇出的 scope 会被剪掉", c.Metadata.Name)
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		for _, want := range []string{
			"scope=${ANOTIFY_PARAM_SCOPE:-}",
			`branch_name="pi-subagent/issue-$issue-$area-$scope-r$round"`,
			"Refs #$issue",
			"Fixes #$issue",
			"00-issue-$issue.txt",
			"01-pr-$pr_num.txt",
			"$part_note",
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s 的脚本缺 %q：拆分分支的 scope 分支名 / PR 关键字 / join 产物没落地", c.Metadata.Name, want)
			}
		}
	}
	if checked < 11 {
		t.Fatalf("只检查了 %d 个 implement 能力，守卫会空转", checked)
	}
	for _, name := range []string{"anotify-review", "anotify-fix"} {
		c := findCap(res.Capabilities, name)
		if c == nil {
			t.Fatalf("缺能力 %s", name)
		}
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(c.Spec.Params, &schema); err != nil {
			t.Fatalf("%s.params 不是 JSON: %v", name, err)
		}
		if _, ok := schema.Properties["scope"]; !ok {
			t.Fatalf("%s.params 没声明 scope：scope 在 review/fix 环里会丢", name)
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		if !strings.Contains(body, "scope=${ANOTIFY_PARAM_SCOPE:-}") || !strings.Contains(body, "--arg scope \"$scope\"") {
			t.Fatalf("%s 没有把 scope 透传下去", name)
		}
	}
}

const recordJoinGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  'pr view') printf '%s\n' "${GH_PR_STATE:-OPEN}" ;;
esac
exit 0
`

func runIssueFixRecordJoin(t *testing.T, join string) (int, string, string) {
	t.Helper()
	shell := openShell(t)
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	capability := findCap(res.Capabilities, "anotify-record")
	if capability == nil {
		t.Fatal("渲染后找不到 anotify-record")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	artDir := filepath.Join(root, "artifacts")
	ghLog := filepath.Join(root, "gh.log")
	for _, dir := range []string{bin, artDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("建 %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(recordJoinGhStub), 0o755); err != nil {
		t.Fatalf("写 gh stub: %v", err)
	}
	script := filepath.Join(root, "run.sh")
	body := capability.Spec.Run.Files[capability.Spec.Run.Entrypoint]
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("写 run.sh: %v", err)
	}
	cmd := exec.Command(shell.path, script)
	cmd.Dir = root
	cmd.Env = []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + root,
		"TMPDIR=" + root,
		"ANOTIFY_ARTIFACT_DIR=" + artDir,
		"GH_LOG=" + ghLog,
		"BASE_BRANCH=develop",
		"REPO_DIR=" + root,
		protocol.ParamEnvName("join") + "=" + join,
	}
	out, err := runStrict(t, shell, capability.Metadata.Name, cmd)
	exit := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("record 起不来: %v", err)
		}
		exit = exitErr.ExitCode()
	}
	ghCalls := ""
	if raw, readErr := os.ReadFile(ghLog); readErr == nil {
		ghCalls = string(raw)
	}
	return exit, out, ghCalls
}

func TestIssueFixRecordJoinAggregateCommentsAndCloses(t *testing.T) {
	join := `{"count":3,"policy":"all_settled","descendants":{"total":9,"succeeded":9,"failed":0,"cancelled":0,"abandoned":0},"members":[` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1231.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1232.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1233.txt"}]}]}`
	exit, output, ghCalls := runIssueFixRecordJoin(t, join)
	if exit != 0 {
		t.Fatalf("全成功聚合 record 退出 %d\n%s", exit, output)
	}
	for _, want := range []string{"issue comment 1224", "issue close 1224", "PR #1231", "PR #1232", "PR #1233", "Refs #1224"} {
		if !strings.Contains(ghCalls, want) {
			t.Fatalf("聚合 record 的 gh 调用缺 %q：%s", want, ghCalls)
		}
	}
}

func TestIssueFixRecordJoinAggregateFailureLeavesIssueOpen(t *testing.T) {
	join := `{"count":2,"policy":"all_settled","descendants":{"total":5,"succeeded":4,"failed":1,"cancelled":0,"abandoned":0},"members":[` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1231.txt"}]},` +
		`{"phase":"failed","artifacts":[{"path":"artifacts/00-issue-1224.txt"}]}]}`
	exit, output, ghCalls := runIssueFixRecordJoin(t, join)
	if exit != 0 {
		t.Fatalf("有分支失败的聚合 record 仍应完成评论，退出 %d\n%s", exit, output)
	}
	if !strings.Contains(ghCalls, "issue comment 1224") || !strings.Contains(ghCalls, "未成功") {
		t.Fatalf("失败分支的聚合评论没写清未成功：%s", ghCalls)
	}
	if strings.Contains(ghCalls, "issue close 1224") {
		t.Fatalf("有分支失败时不许关 issue：%s", ghCalls)
	}
}

func TestIssueFixRecordSingleJoinIsQuietNoop(t *testing.T) {
	join := `{"count":1,"policy":"all_settled","members":[{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1231.txt"}]}]}`
	exit, output, ghCalls := runIssueFixRecordJoin(t, join)
	if exit != 0 {
		t.Fatalf("single 路径的 join 收尾应安静退出，退出 %d\n%s", exit, output)
	}
	if ghCalls != "" {
		t.Fatalf("single 路径的 join 收尾不该再评论/关单：%s", ghCalls)
	}
}

func TestIssueFixRecordJoinMissingIssueMarkerIsRed(t *testing.T) {
	join := `{"count":2,"policy":"all_settled","members":[{"phase":"succeeded","artifacts":[{"path":"artifacts/agent.log"}]},{"phase":"succeeded","artifacts":[{"path":"artifacts/agent.log"}]}]}`
	exit, output, ghCalls := runIssueFixRecordJoin(t, join)
	if exit != 1 {
		t.Fatalf("找不到 issue 号必须判失败，退出 %d\n%s", exit, output)
	}
	if !strings.Contains(output, "00-issue") {
		t.Fatalf("失败输出没指出缺 00-issue 产物：%s", output)
	}
	if ghCalls != "" {
		t.Fatalf("找不到 issue 号时不许乱调 gh：%s", ghCalls)
	}
}

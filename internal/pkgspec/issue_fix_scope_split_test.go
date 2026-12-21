package pkgspec

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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
		if emit.target != "anotify-implement" {
			t.Fatalf("第 %d 支目标 %q，期望 anotify-implement\n%s", i+1, emit.target, run.output)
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
		if area, _ := emit.data["area"].(string); area != "web" {
			t.Fatalf("第 %d 支 area=%q，期望 web", i+1, area)
		}
	}
}

func TestIssueFixTriageSplitPartAreaOverride(t *testing.T) {
	verdict := `{"valid":true,"reason":"两块独立","area":"web","areas":"web","touchesShared":false,"scope":"split","split":[{"key":"a","area":"playbook","title":"playbook 侧","files":["x.yaml"],"why":"独立模块"},{"key":"b","title":"web 侧","files":["y.html"],"why":"独立页面"}]}`
	run := runIssueFixTriage(t, map[string]string{"TRIAGE_VERDICT": verdict})
	if run.exit != 0 {
		t.Fatalf("带 part.area 的 split 应正常扇出，退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 2 || run.emits[0].target != "anotify-implement" || run.emits[1].target != "anotify-implement" {
		t.Fatalf("split 应统一 emit 单个 implement 能力：%+v\n%s", run.emits, run.output)
	}
	for i, want := range []string{"playbook", "web"} {
		if area, _ := run.emits[i].data["area"].(string); area != want {
			t.Fatalf("第 %d 支 area=%q，期望 %q", i+1, area, want)
		}
	}
	if areas, _ := run.emits[0].data["areas"].(string); areas != "playbook" {
		t.Fatalf("part.area=playbook 时 areas=%q，期望 playbook（不能把整条 areas 灌给单模块支）", areas)
	}
	if areas, _ := run.emits[1].data["areas"].(string); areas != "web" {
		t.Fatalf("缺省 part 的 areas=%q，期望 web", areas)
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
	if len(run.emits) != 1 || run.emits[0].target != "anotify-implement" || run.emits[0].id != "triage-implement" {
		t.Fatalf("缺省 scope 应只 emit 一条 implement，实际 %+v\n%s", run.emits, run.output)
	}
	if area, _ := run.emits[0].data["area"].(string); area != "web" {
		t.Fatalf("single 路径 dispatch 必须显式带 area=web：%+v", run.emits[0].data)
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
		if c.Metadata.Name != "anotify-implement" {
			continue
		}
		checked++
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(c.Spec.Params, &schema); err != nil {
			t.Fatalf("%s.params 不是 JSON: %v", c.Metadata.Name, err)
		}
		for _, key := range []string{"area", "scope"} {
			if _, ok := schema.Properties[key]; !ok {
				t.Fatalf("%s.params 没声明 %s：triage 派发的参数会被剪掉", c.Metadata.Name, key)
			}
		}
		body := c.Spec.Run.Files[c.Spec.Run.Entrypoint]
		for _, want := range []string{
			"area=${ANOTIFY_PARAM_AREA:-cross}",
			"areas=${ANOTIFY_PARAM_AREAS:-$area}",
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
	if checked != 1 {
		t.Fatalf("implement 应只有一个能力，实际检查了 %d 个", checked)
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
  'pr view')
    num=$3
    var="GH_PR_STATE_$num"
    eval "st=\${$var:-}"
    [ -n "$st" ] || st=${GH_PR_STATE:-OPEN}
    printf '%s\n' "$st"
    ;;
esac
exit 0
`

func runIssueFixRecordScript(t *testing.T, params map[string]string) (int, string, string) {
	return runIssueFixRecordScriptEnv(t, params, nil)
}

func runIssueFixRecordScriptEnv(t *testing.T, params map[string]string, extra map[string]string) (int, string, string) {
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
	}
	for _, key := range sortedKeys(params) {
		cmd.Env = append(cmd.Env, protocol.ParamEnvName(key)+"="+params[key])
	}
	for _, key := range sortedKeys(extra) {
		cmd.Env = append(cmd.Env, key+"="+extra[key])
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

func runIssueFixRecordJoin(t *testing.T, join string) (int, string, string) {
	return runIssueFixRecordScript(t, map[string]string{"join": join})
}

func TestIssueFixRecordJoinAggregateWaitsForMergedBeforeClosing(t *testing.T) {
	join := `{"count":3,"policy":"all_settled","descendants":{"total":9,"succeeded":9,"failed":0,"cancelled":0,"abandoned":0},"members":[` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1231.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1232.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1233.txt"}]}]}`
	exit, output, ghCalls := runIssueFixRecordJoin(t, join)
	if exit != 0 {
		t.Fatalf("全成功但 PR 仍 OPEN 的聚合 record 退出 %d\n%s", exit, output)
	}
	for _, want := range []string{"issue comment 1224", "PR #1231", "PR #1232", "PR #1233", "Refs #1224", "PR 尚未全部 MERGED"} {
		if !strings.Contains(ghCalls, want) {
			t.Fatalf("聚合 record 的 gh 调用缺 %q：%s", want, ghCalls)
		}
	}
	if strings.Contains(ghCalls, "issue close 1224") || strings.Contains(ghCalls, "全部分支成功且各 PR 已合并") {
		t.Fatalf("PR 还 OPEN 时不许关 issue 或宣称全合并：%s", ghCalls)
	}
	for _, line := range strings.Split(ghCalls, "\n") {
		if strings.Contains(line, "PR #1231") && strings.Contains(line, "PR #1232") {
			t.Fatalf("多条 PR 被粘在同一行（命令替换吃掉了换行）：%s", ghCalls)
		}
	}
}

func TestIssueFixRecordJoinAggregateClosesAfterAllMerged(t *testing.T) {
	join := `{"count":3,"policy":"all_settled","descendants":{"total":9,"succeeded":9,"failed":0,"cancelled":0,"abandoned":0},"members":[` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1231.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1232.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1233.txt"}]}]}`
	exit, output, ghCalls := runIssueFixRecordScriptEnv(t, map[string]string{"join": join}, map[string]string{"GH_PR_STATE": "MERGED"})
	if exit != 0 {
		t.Fatalf("全成功且全部 MERGED 的聚合 record 退出 %d\n%s", exit, output)
	}
	for _, want := range []string{"issue comment 1224", "issue close 1224", "PR #1231：MERGED", "PR #1232：MERGED", "PR #1233：MERGED", "全部分支成功且各 PR 已合并"} {
		if !strings.Contains(ghCalls, want) {
			t.Fatalf("聚合 record 的 gh 调用缺 %q：%s", want, ghCalls)
		}
	}
}

func TestIssueFixRecordJoinAggregatePartialMergeKeepsIssueOpen(t *testing.T) {
	join := `{"count":2,"policy":"all_settled","descendants":{"total":6,"succeeded":6,"failed":0,"cancelled":0,"abandoned":0},"members":[` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1231.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1232.txt"}]}]}`
	for _, other := range []string{"OPEN", "CLOSED", "UNKNOWN"} {
		t.Run(other, func(t *testing.T) {
			exit, output, ghCalls := runIssueFixRecordScriptEnv(t, map[string]string{"join": join}, map[string]string{
				"GH_PR_STATE_1231": "MERGED",
				"GH_PR_STATE_1232": other,
			})
			if exit != 0 {
				t.Fatalf("部分 PR 未合并的聚合 record 退出 %d\n%s", exit, output)
			}
			for _, want := range []string{"issue comment 1224", "PR #1231：MERGED", "PR #1232：" + other, "PR 尚未全部 MERGED"} {
				if !strings.Contains(ghCalls, want) {
					t.Fatalf("聚合 record 的 gh 调用缺 %q：%s", want, ghCalls)
				}
			}
			if strings.Contains(ghCalls, "issue close 1224") {
				t.Fatalf("有 PR 状态为 %s 时不许关 issue：%s", other, ghCalls)
			}
		})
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

func TestIssueFixTriageSplitRejectsUnknownPartAreaBeforeAnyEmit(t *testing.T) {
	verdict := `{"valid":true,"reason":"两支","area":"web","areas":"web","touchesShared":false,"scope":"split","split":[{"key":"a","area":"web","title":"web 侧","files":["a.html"],"why":"独立"},{"key":"b","area":"frontend","title":"未知模块","files":["b.html"],"why":"独立"}]}`
	run := runIssueFixTriage(t, map[string]string{"TRIAGE_VERDICT": verdict})
	if run.exit != 1 {
		t.Fatalf("split 的 part.area 没有对应 implement 能力必须判失败，退出 %d\n%s", run.exit, run.output)
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-record" || run.emits[0].id != "triage-failed" {
		t.Fatalf("未知 part.area 必须在任何 implement emit 之前失败并只 emit record(triage-failed)，实际 %+v\n%s", run.emits, run.output)
	}
	if findings, _ := run.emits[0].data["findings"].(string); !strings.Contains(findings, "frontend") || !strings.Contains(findings, "implement") {
		t.Fatalf("findings 没说明 unknown part.area 或可用 implement 能力：%q", findings)
	}
}

func TestIssueFixTriageSplitAreaWhitelistMatchesModules(t *testing.T) {
	res := loadExample(t, "../../examples/playbooks/issue-fix")
	triage := findCap(res.Capabilities, "anotify-triage")
	if triage == nil {
		t.Fatal("缺 anotify-triage")
	}
	var cfg struct {
		Modules []struct {
			Area string `json:"area"`
		} `json:"modules"`
	}
	raw, err := os.ReadFile("../../.anotify/modules.json")
	if err != nil {
		t.Fatalf("读 .anotify/modules.json: %v", err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("解析 .anotify/modules.json: %v", err)
	}
	var areas []string
	for _, m := range cfg.Modules {
		if m.Area != "" {
			areas = append(areas, m.Area)
		}
	}
	if len(areas) < 2 {
		t.Fatalf("modules.json 的 area 太少：%v", areas)
	}
	sort.Strings(areas)
	want := `split_areas="` + strings.Join(areas, " ") + `"`
	body := triage.Spec.Run.Files[triage.Spec.Run.Entrypoint]
	if !strings.Contains(body, want) {
		t.Fatalf("triage 脚本的 part.area 白名单与 modules.json 漂移：期望包含 %s\n%s", want, body)
	}
	if len(triage.Spec.Next) != 3 {
		t.Fatalf("triage.next 应只有 record/fix/implement 三项，实际 %v", triage.Spec.Next)
	}
	foundImplement := false
	for _, next := range triage.Spec.Next {
		if strings.Contains(next, "-implement-") {
			t.Fatalf("triage.next 仍残留分模块 implement 能力：%s", next)
		}
		if next == "anotify-implement" {
			foundImplement = true
		}
	}
	if !foundImplement {
		t.Fatalf("triage.next 缺单个 anotify-implement：%v", triage.Spec.Next)
	}
}

func TestIssueFixRecordFailureOutcomesExitNonZero(t *testing.T) {
	cases := []struct {
		name    string
		params  map[string]string
		wantOut []string
	}{
		{
			name: "stuck-no-pr",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "stuck", "findings": "执行体没完成",
			},
			wantOut: []string{"issue comment 1224", "执行体没能完成"},
		},
		{
			name: "stuck-with-pr",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "stuck",
				"pr": "https://github.com/acme/repo/pull/1231", "findings": "门禁失败",
			},
			wantOut: []string{"issue comment 1224", "pr comment 1231", "anotify:review-rejected"},
		},
		{
			name: "escalate",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "escalate",
				"pr": "https://github.com/acme/repo/pull/1231",
			},
			wantOut: []string{"issue comment 1224", "第 3 轮 review 仍未通过", "pr comment 1231", "anotify:review-rejected"},
		},
		{
			name: "failure",
			params: map[string]string{
				"repo": "acme/repo", "issue": "1224", "outcome": "failure", "findings": "脚本失败",
			},
			wantOut: []string{"issue comment 1224", "这一跳没能完成"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exit, output, ghCalls := runIssueFixRecordScript(t, tc.params)
			if exit != 1 {
				t.Fatalf("分支失败收尾的 record 必须非零退出（聚合靠它判分支未成功），退出 %d\n%s", exit, output)
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(ghCalls, want) {
					t.Fatalf("失败收尾缺少 %q：\n%s", want, ghCalls)
				}
			}
		})
	}
}

func TestIssueFixRecordJoinAggregateBranchWithoutPRLeavesIssueOpen(t *testing.T) {
	join := `{"count":2,"policy":"all_settled","descendants":{"total":5,"succeeded":5,"failed":0,"cancelled":0,"abandoned":0},"members":[` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1231.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"}]}]}`
	exit, output, ghCalls := runIssueFixRecordJoin(t, join)
	if exit != 0 {
		t.Fatalf("有分支没产出 PR 的聚合 record 仍应评论后成功退出，退出 %d\n%s", exit, output)
	}
	if !strings.Contains(ghCalls, "issue comment 1224") || !strings.Contains(ghCalls, "未成功") || !strings.Contains(ghCalls, "缺 PR") {
		t.Fatalf("缺 PR 分支没有被判成未成功：%s", ghCalls)
	}
	if strings.Contains(ghCalls, "issue close 1224") || strings.Contains(ghCalls, "全部分支成功") {
		t.Fatalf("pr_count < join_count 时不许关 issue 或称全成功：%s", ghCalls)
	}
}

func TestIssueFixRecordJoinAggregateFailedDescendantLeavesIssueOpen(t *testing.T) {
	join := `{"count":2,"policy":"all_settled","descendants":{"total":6,"succeeded":5,"failed":1,"cancelled":0,"abandoned":0},"members":[` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1231.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1232.txt"}]}]}`
	exit, output, ghCalls := runIssueFixRecordJoin(t, join)
	if exit != 0 {
		t.Fatalf("escalate 分支的聚合 record 仍应评论后成功退出，退出 %d\n%s", exit, output)
	}
	if !strings.Contains(ghCalls, "issue comment 1224") || !strings.Contains(ghCalls, "未成功") || !strings.Contains(ghCalls, "任务 1 个") {
		t.Fatalf("成员 phase=succeeded 但子树里有失败任务（record 退 1）时必须判未成功：%s", ghCalls)
	}
	if strings.Contains(ghCalls, "issue close 1224") || strings.Contains(ghCalls, "全部分支成功") {
		t.Fatalf("有失败后代任务时不许关 issue 或称全成功：%s", ghCalls)
	}
}

func TestIssueFixRecordJoinAggregateAllFailedStillCommentsWithoutClose(t *testing.T) {
	join := `{"count":2,"policy":"all_settled","descendants":{"total":4,"succeeded":2,"failed":2,"cancelled":0,"abandoned":0},"members":[` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"}]},` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"}]}]}`
	exit, output, ghCalls := runIssueFixRecordJoin(t, join)
	if exit != 0 {
		t.Fatalf("所有分支都没 PR 时应评论不关单并成功退出，退出 %d\n%s", exit, output)
	}
	if !strings.Contains(ghCalls, "issue comment 1224") || !strings.Contains(ghCalls, "未成功") || !strings.Contains(ghCalls, "缺 PR 的分支 2 支") {
		t.Fatalf("全失败没有 PR 的聚合评论缺说明：%s", ghCalls)
	}
	if strings.Contains(ghCalls, "issue close 1224") {
		t.Fatalf("全失败时不许关 issue：%s", ghCalls)
	}
}

func TestIssueFixRecordJoinAggregateDoesNotDoubleCountMembers(t *testing.T) {
	join := `{"count":2,"policy":"all_settled","descendants":{"total":5,"succeeded":4,"failed":1,"cancelled":0,"abandoned":0},"members":[` +
		`{"phase":"succeeded","artifacts":[{"path":"artifacts/00-issue-1224.txt"},{"path":"artifacts/01-pr-1231.txt"}]},` +
		`{"phase":"failed","artifacts":[{"path":"artifacts/00-issue-1224.txt"}]}]}`
	exit, output, ghCalls := runIssueFixRecordJoin(t, join)
	if exit != 0 {
		t.Fatalf("失败成员聚合应评论后退出 0，退出 %d\n%s", exit, output)
	}
	if !strings.Contains(ghCalls, "failed/cancelled/abandoned 任务 1 个") {
		t.Fatalf("失败计数没有按 descendants 单一口径（成员被重复计数）：%s", ghCalls)
	}
	if strings.Contains(ghCalls, "任务 2 个") {
		t.Fatalf("failed 成员被重复计数成 2：%s", ghCalls)
	}
	if strings.Contains(ghCalls, "issue close 1224") {
		t.Fatalf("有失败成员时不许关 issue：%s", ghCalls)
	}
}

const issueFlowGhStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  'issue view')
    case "$*" in
      *"--json comments"*) printf '%s\n' '{"comments":[]}' ;;
      *) printf '%s\n' "${GH_ISSUE_STATE:-OPEN}" ;;
    esac
    ;;
  'pr checks')
    printf '%s\n' "${GH_PR_CHECKS:-[]}"
    [ "${GH_CHECKS_EXIT:-0}" -eq 0 ] || exit "${GH_CHECKS_EXIT}"
    ;;
  'run view')
    printf '%s\n' "${GH_RUN_LOG:-}"
    ;;
  'pr view')
    case "$*" in
      *headRefOid*) ;;
      *headRefName*) printf '%s\n' "${GH_PR_HEAD-main}" ;;
      *mergeable,mergeStateStatus*)
        if [ "${GH_PR_MERGE_EXIT:-0}" -ne 0 ]; then exit "${GH_PR_MERGE_EXIT}"; fi
        if [ -n "${GH_PR_MERGE_JSON:-}" ]; then
          printf '%s\n' "$GH_PR_MERGE_JSON"
        else
          printf '%s\n' '{"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}'
        fi
        ;;
      *) printf '%s\n' "${GH_PR_STATE:-OPEN}" ;;
    esac
    ;;
esac
exit 0
`

const issueFlowPiStub = `#!/bin/sh
last=
for a in "$@"; do last=$a; done
printf '%s' "$last" > "$PI_PROMPT_LOG"
case "${PI_MODE:?}" in
  implement)
    branch=$(git rev-parse --abbrev-ref HEAD)
    printf '%s\n' "$branch" > "$PI_BRANCH_LOG"
    echo "impl" > "impl-$$.txt"
    git add -A
    git commit -q -m "impl"
    git push -q origin "HEAD:$branch"
    printf '{"ok":true,"pr":"%s","branch":"%s","reason":"done"}\n' "$PI_PR_URL" "$branch" > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
    ;;
  fix)
    echo "fix" > "fix-$$.txt"
    git add -A
    git commit -q -m "fix"
    git push -q origin "HEAD:$FIX_BRANCH"
    printf '{"ok":true,"reason":"fixed"}\n' > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
    ;;
  review|triage)
    printf '%s' "$PI_VERDICT_JSON" > "$ANOTIFY_ARTIFACT_DIR/agent-verdict.json"
    ;;
  *)
    echo "unknown PI_MODE=${PI_MODE:-}" >&2
    exit 2
    ;;
esac
exit 0
`

type issueFlowRun struct {
	exit   int
	output string
	emits  []prTriageEmit
	artDir string
	prompt string
	branch string
}

type issueFlow struct {
	t         *testing.T
	shell     strictShell
	res       *RenderResult
	root      string
	repoDir   string
	originDir string
	bin       string
	emitDir   string
	ghLog     string
	promptLog string
	branchLog string
	seq       int
}

func runFlowGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git -C %s %v 失败: %v\n%s", dir, args, err, out)
	}
	return string(out)
}

func newIssueFlow(t *testing.T) *issueFlow {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("没有 git：%v", err)
	}
	root := t.TempDir()
	f := &issueFlow{
		t:         t,
		shell:     openShell(t),
		res:       loadExample(t, "../../examples/playbooks/issue-fix"),
		root:      root,
		repoDir:   filepath.Join(root, "repo"),
		originDir: filepath.Join(root, "origin.git"),
		bin:       filepath.Join(root, "bin"),
		emitDir:   filepath.Join(root, "emit"),
		ghLog:     filepath.Join(root, "gh.log"),
		promptLog: filepath.Join(root, "prompt.log"),
		branchLog: filepath.Join(root, "branch.log"),
	}
	for _, dir := range []string{f.repoDir, f.bin, filepath.Join(root, "tmp")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("建 %s: %v", dir, err)
		}
	}
	for _, stub := range []struct{ name, body string }{
		{"gh", issueFlowGhStub},
		{"anode", triageAnodeStub},
		{"pi", issueFlowPiStub},
	} {
		if err := os.WriteFile(filepath.Join(f.bin, stub.name), []byte(stub.body), 0o755); err != nil {
			t.Fatalf("写 %s stub: %v", stub.name, err)
		}
	}
	if out, err := exec.Command("git", "init", "-q", f.repoDir).CombinedOutput(); err != nil {
		t.Fatalf("git init repo: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "init", "-q", "--bare", f.originDir).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare origin: %v\n%s", err, out)
	}
	runFlowGit(t, f.repoDir, "symbolic-ref", "HEAD", "refs/heads/main")
	runFlowGit(t, f.repoDir, "config", "user.email", "test@example.com")
	runFlowGit(t, f.repoDir, "config", "user.name", "test")
	modules := `{"modules":[{"area":"web","agents":"web-src/AGENTS.md","verify":[]},{"area":"playbook","agents":"internal/pkgspec/AGENTS.md","verify":[]}],"commonGuards":[]}`
	if err := os.MkdirAll(filepath.Join(f.repoDir, ".anotify"), 0o755); err != nil {
		t.Fatalf("建 .anotify: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, ".anotify", "modules.json"), []byte(modules), 0o644); err != nil {
		t.Fatalf("写 modules.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("写 README: %v", err)
	}
	runFlowGit(t, f.repoDir, "add", "-A")
	runFlowGit(t, f.repoDir, "commit", "-q", "-m", "base")
	runFlowGit(t, f.repoDir, "remote", "add", "origin", f.originDir)
	runFlowGit(t, f.repoDir, "push", "-q", "-u", "origin", "main")
	return f
}

func (f *issueFlow) run(capName string, params map[string]string, extras map[string]string) issueFlowRun {
	f.t.Helper()
	f.seq++
	artDir := filepath.Join(f.root, fmt.Sprintf("artifacts-%d", f.seq))
	if err := os.RemoveAll(f.emitDir); err != nil {
		f.t.Fatalf("清 emit 目录: %v", err)
	}
	for _, dir := range []string{artDir, f.emitDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			f.t.Fatalf("建 %s: %v", dir, err)
		}
	}
	_ = os.Remove(f.promptLog)
	_ = os.Remove(f.branchLog)
	capability := findCap(f.res.Capabilities, capName)
	if capability == nil {
		f.t.Fatalf("渲染后找不到 %s（有：%v）", capName, capNames(f.res.Capabilities))
	}
	script := filepath.Join(f.root, fmt.Sprintf("run-%d.sh", f.seq))
	body := capability.Spec.Run.Files[capability.Spec.Run.Entrypoint]
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		f.t.Fatalf("写 run.sh: %v", err)
	}
	env := map[string]string{
		"PATH":                 f.bin + ":" + os.Getenv("PATH"),
		"HOME":                 f.root,
		"TMPDIR":               filepath.Join(f.root, "tmp"),
		"REPO_DIR":             f.repoDir,
		"BASE_BRANCH":          "main",
		"ANOTIFY_ARTIFACT_DIR": artDir,
		"EMIT_DIR":             f.emitDir,
		"GH_LOG":               f.ghLog,
		"PI_PROMPT_LOG":        f.promptLog,
		"PI_BRANCH_LOG":        f.branchLog,
		"AGENT_CMD":            "pi",
		"AGENT_ARGS":           "",
		"ROUND_LIMIT":          "3",
	}
	for key, value := range params {
		env[protocol.ParamEnvName(key)] = value
	}
	for key, value := range extras {
		env[key] = value
	}
	cmd := exec.Command(f.shell.path, script)
	cmd.Dir = f.root
	for _, key := range sortedKeys(env) {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	out, err := runStrict(f.t, f.shell, capName, cmd)
	exit := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			f.t.Fatalf("%s 起不来: %v", capName, err)
		}
		exit = exitErr.ExitCode()
	}
	run := issueFlowRun{
		exit:   exit,
		output: out,
		emits:  prTriageNotifyEmits(f.t, f.emitDir),
		artDir: artDir,
	}
	if raw, err := os.ReadFile(f.promptLog); err == nil {
		run.prompt = string(raw)
	}
	if raw, err := os.ReadFile(f.branchLog); err == nil {
		run.branch = strings.TrimSpace(string(raw))
	}
	return run
}

func emitParams(emit prTriageEmit) map[string]string {
	out := map[string]string{}
	for key, value := range emit.data {
		switch v := value.(type) {
		case string:
			out[key] = v
		case float64:
			out[key] = fmt.Sprintf("%.0f", v)
		case bool:
			if v {
				out[key] = "true"
			} else {
				out[key] = "false"
			}
		}
	}
	return out
}

func TestIssueFixImplementSinglePathBranchPromptAndArtifacts(t *testing.T) {
	f := newIssueFlow(t)
	prURL := "https://github.com/acme/repo/pull/1240"
	run := f.run("anotify-implement", map[string]string{
		"repo": "acme/repo", "issue": "1234", "round": "1", "area": "web", "areas": "web", "touchesShared": "false",
	}, map[string]string{
		"PI_MODE": "implement", "PI_PR_URL": prURL,
	})
	if run.exit != 0 {
		t.Fatalf("single 路径 implement 退出 %d\n%s", run.exit, run.output)
	}
	if run.branch != "pi-subagent/issue-1234-web-r1" {
		t.Fatalf("single 路径分支名 %q，期望 pi-subagent/issue-1234-web-r1", run.branch)
	}
	if !strings.Contains(run.prompt, "Fixes #1234") {
		t.Fatalf("single 路径 prompt 没要求 Fixes #1234：\n%s", run.prompt)
	}
	if strings.Contains(run.prompt, "这一条 issue 被 triage 判成 scope=split") {
		t.Fatalf("single 路径 prompt 不该带拆分说明：\n%s", run.prompt)
	}
	for name, want := range map[string]string{
		"00-issue-1234.txt": "1234\n",
		"01-pr-1240.txt":    prURL + "\n",
	} {
		raw, err := os.ReadFile(filepath.Join(run.artDir, name))
		if err != nil {
			t.Fatalf("缺 join 产物 %s: %v", name, err)
		}
		if string(raw) != want {
			t.Fatalf("%s 内容 %q，期望 %q", name, raw, want)
		}
	}
	if len(run.emits) != 1 || run.emits[0].target != "anotify-review" {
		t.Fatalf("implement 应 emit review，实际 %+v\n%s", run.emits, run.output)
	}
	if got, _ := run.emits[0].data["branch"].(string); got != "pi-subagent/issue-1234-web-r1" {
		t.Fatalf("emit review 的 branch=%q", got)
	}
}

func TestIssueFixImplementAreaParamDrivesPromptAndDefaultCross(t *testing.T) {
	f := newIssueFlow(t)
	moduleRun := f.run("anotify-implement", map[string]string{
		"repo": "acme/repo", "issue": "1401", "round": "1",
		"area": "playbook", "areas": "playbook", "touchesShared": "false",
	}, map[string]string{
		"PI_MODE": "implement", "PI_PR_URL": "https://github.com/acme/repo/pull/1401",
	})
	if moduleRun.exit != 0 {
		t.Fatalf("area=playbook 的 implement 退出 %d\n%s", moduleRun.exit, moduleRun.output)
	}
	if moduleRun.branch != "pi-subagent/issue-1401-playbook-r1" {
		t.Fatalf("area=playbook 分支名 %q", moduleRun.branch)
	}
	for _, want := range []string{"这次改动归在模块 **playbook**", "internal/pkgspec/AGENTS.md"} {
		if !strings.Contains(moduleRun.prompt, want) {
			t.Fatalf("area=playbook 的 prompt 缺 %q：\n%s", want, moduleRun.prompt)
		}
	}
	if strings.Contains(moduleRun.prompt, "这次改动**跨模块**") {
		t.Fatalf("显式 area 不该走跨模块说明：\n%s", moduleRun.prompt)
	}

	crossRun := f.run("anotify-implement", map[string]string{
		"repo": "acme/repo", "issue": "1402", "round": "1",
		"areas": "web,playbook", "touchesShared": "true",
	}, map[string]string{
		"PI_MODE": "implement", "PI_PR_URL": "https://github.com/acme/repo/pull/1402",
	})
	if crossRun.exit != 0 {
		t.Fatalf("缺省 area 的 implement 退出 %d\n%s", crossRun.exit, crossRun.output)
	}
	if crossRun.branch != "pi-subagent/issue-1402-cross-r1" {
		t.Fatalf("缺省 area 应走 cross，分支名 %q", crossRun.branch)
	}
	for _, want := range []string{"这次改动**跨模块**（web,playbook）", "AGENTS.md（仓库级红线）", "web-src/AGENTS.md", "internal/pkgspec/AGENTS.md"} {
		if !strings.Contains(crossRun.prompt, want) {
			t.Fatalf("缺省 area=cross 的 prompt 缺 %q：\n%s", want, crossRun.prompt)
		}
	}
	if len(crossRun.emits) != 1 || crossRun.emits[0].target != "anotify-review" {
		t.Fatalf("缺省 area 完成后应 emit review，实际 %+v\n%s", crossRun.emits, crossRun.output)
	}
	if area, _ := crossRun.emits[0].data["area"].(string); area != "cross" {
		t.Fatalf("缺省 area 的 emit area=%q，期望 cross", area)
	}
}

func TestIssueFixScopedFlowImplementReviewFixReview(t *testing.T) {
	f := newIssueFlow(t)
	prURL := "https://github.com/acme/repo/pull/1231"
	branchName := "pi-subagent/issue-1234-web-a-r1"
	impl := f.run("anotify-implement", map[string]string{
		"repo": "acme/repo", "issue": "1234", "round": "1", "area": "web", "areas": "web", "touchesShared": "false",
		"scope": "a", "findings": "拆分第 1/2 支（scope=a）：capabilities 行内条件胶囊；独立页面",
	}, map[string]string{
		"PI_MODE": "implement", "PI_PR_URL": prURL,
	})
	if impl.exit != 0 {
		t.Fatalf("scoped implement 退出 %d\n%s", impl.exit, impl.output)
	}
	if impl.branch != branchName {
		t.Fatalf("scoped 分支名 %q，期望 %q", impl.branch, branchName)
	}
	for _, want := range []string{"scope=a", "拆分第 1/2 支", "Refs #1234", "这一条 issue 被 triage 判成 scope=split"} {
		if !strings.Contains(impl.prompt, want) {
			t.Fatalf("scoped implement prompt 缺 %q：\n%s", want, impl.prompt)
		}
	}
	for name, want := range map[string]string{
		"00-issue-1234.txt": "1234\n",
		"01-pr-1231.txt":    prURL + "\n",
	} {
		raw, err := os.ReadFile(filepath.Join(impl.artDir, name))
		if err != nil {
			t.Fatalf("scoped implement 缺 join 产物 %s: %v", name, err)
		}
		if string(raw) != want {
			t.Fatalf("%s 内容 %q，期望 %q", name, raw, want)
		}
	}
	if len(impl.emits) != 1 || impl.emits[0].target != "anotify-review" {
		t.Fatalf("scoped implement 应 emit review，实际 %+v\n%s", impl.emits, impl.output)
	}
	if got, _ := impl.emits[0].data["scope"].(string); got != "a" {
		t.Fatalf("implement→review 丢了 scope：%+v", impl.emits[0].data)
	}
	if got, _ := impl.emits[0].data["branch"].(string); got != branchName {
		t.Fatalf("implement→review 的 branch=%q，期望 %q", got, branchName)
	}

	review1 := f.run("anotify-review", emitParams(impl.emits[0]), map[string]string{
		"PI_MODE": "review", "PI_VERDICT_JSON": `{"approved":false,"findings":"先修这个"}`,
	})
	if review1.exit != 0 {
		t.Fatalf("review 第 1 轮退出 %d\n%s", review1.exit, review1.output)
	}
	if len(review1.emits) != 1 || review1.emits[0].target != "anotify-fix" {
		t.Fatalf("review 未通过应 emit fix，实际 %+v\n%s", review1.emits, review1.output)
	}
	if got, _ := review1.emits[0].data["scope"].(string); got != "a" {
		t.Fatalf("review→fix 丢了 scope：%+v", review1.emits[0].data)
	}
	if got, _ := review1.emits[0].data["branch"].(string); got != branchName {
		t.Fatalf("review→fix 的 branch=%q，期望 %q", got, branchName)
	}

	fix := f.run("anotify-fix", emitParams(review1.emits[0]), map[string]string{
		"PI_MODE": "fix", "FIX_BRANCH": branchName,
	})
	if fix.exit != 0 {
		t.Fatalf("fix 退出 %d\n%s", fix.exit, fix.output)
	}
	if len(fix.emits) != 1 || fix.emits[0].target != "anotify-review" {
		t.Fatalf("fix 应 emit review，实际 %+v\n%s", fix.emits, fix.output)
	}
	if got, _ := fix.emits[0].data["scope"].(string); got != "a" {
		t.Fatalf("fix→review 丢了 scope：%+v", fix.emits[0].data)
	}
	if got, _ := fix.emits[0].data["branch"].(string); got != branchName {
		t.Fatalf("fix→review 的 branch=%q，期望 %q", got, branchName)
	}
	if got, _ := fix.emits[0].data["round"].(float64); got != 2 {
		t.Fatalf("fix→review 的 round=%v，期望 2", fix.emits[0].data["round"])
	}

	review2 := f.run("anotify-review", emitParams(fix.emits[0]), map[string]string{
		"PI_MODE": "review", "PI_VERDICT_JSON": `{"approved":true,"findings":""}`,
	})
	if review2.exit != 0 {
		t.Fatalf("review 第 2 轮退出 %d\n%s", review2.exit, review2.output)
	}
	if len(review2.emits) != 1 || review2.emits[0].target != "anotify-record" {
		t.Fatalf("review 通过应 emit record，实际 %+v\n%s", review2.emits, review2.output)
	}
	if got, _ := review2.emits[0].data["outcome"].(string); got != "approved" {
		t.Fatalf("review 通过 emit record 的 outcome=%q，期望 approved", got)
	}
	if got, _ := review2.emits[0].data["pr"].(string); got != prURL {
		t.Fatalf("review 通过 emit record 的 pr=%q，期望 %q", got, prURL)
	}
}

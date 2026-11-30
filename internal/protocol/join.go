package protocol

const (
	// JoinPolicyAllSettled 等全部成员进入终态（succeeded/failed/cancelled/abandoned）。
	JoinPolicyAllSettled = "all_settled"
	// JoinPolicyAllSucceeded 要求全部成员 succeeded。
	JoinPolicyAllSucceeded = "all_succeeded"
	// JoinPolicyFirstSucceeded 只等第一个 succeeded 的成员：它允许在父任务还在跑时结算
	// （其余分支继续执行，结果不再影响汇总任务）。
	JoinPolicyFirstSucceeded = "first_succeeded"
)

// JoinPolicies 返回全部策略（声明序，供校验与错误文案使用）。
func JoinPolicies() []string {
	return []string{JoinPolicyAllSettled, JoinPolicyAllSucceeded, JoinPolicyFirstSucceeded}
}

// IsJoinPolicy 报告 p 是不是已知策略（空 = 未声明，不算已知）。
func IsJoinPolicy(p string) bool {
	switch p {
	case JoinPolicyAllSettled, JoinPolicyAllSucceeded, JoinPolicyFirstSucceeded:
		return true
	}
	return false
}

// JoinParamName 是汇聚成员事实在下游 params 里的保留键（同名直取，见 capability.md §4.1）。
//
// 成员事实**不**按条数展开成 params.0/params.1：那样目标能力的参数 schema 必须随 N 变化，
// 而 N 只有运行时才知道。一个对象键让目标只声明一次。
const JoinParamName = "join"

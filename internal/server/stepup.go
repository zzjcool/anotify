package server

import (
	"log/slog"
	"net/http"

	"github.com/zzjcool/anotify/internal/auth"
)

// StepUpProof 是一次「刚刚证明过身份」的材料（#598⑤）：密码账户交当前密码，Passkey 账户交
// 一次性凭证。两种 proof 语义不同，不要抹平 —— 前者验的是密码本身，后者验的是刚签发的断言。
type StepUpProof struct {
	CurrentPassword string
	StepUpToken     string
}

// verifyStepUpOrReject 是所有高危操作的唯一闸门（#957）：先限速，再复核，失败一律 403。
// 本函数不产生 500：proven=false 且 ok=true 是零因子自举（#890），调用方 MarkBootstrapOnly
// 写库失败才由调用方回 500。
func verifyStepUpOrReject(w http.ResponseWriter, r *http.Request, svc *auth.Service, rl *rateLimiters, uid, scope string, proof StepUpProof) (proven, ok bool) {
	if !guardStepUpRate(w, r, rl, uid) {
		return false, false
	}
	proven, err := svc.VerifyCredentialChangeProof(uid, proof.CurrentPassword, proof.StepUpToken, auth.SessionStartFromContext(r.Context()))
	if err != nil {
		slog.Warn("step-up rejected",
			"event", "auth.stepup.rejected",
			"scope", scope,
			"user_id", uid,
			"ip", rl.clientIP(r),
			"error", err.Error(),
		)
		writeErr(w, 403, auth.UserMessage(err))
		return false, false
	}
	return proven, true
}

// guardStepUpRate 是复核类入口共用的两维额度（10/min/IP + 10/min/user）：它同时限住
// 「偷到会话 Cookie 的人拿 argon2 猜机主密码」与这类入口的 CPU 放大（#957）。
func guardStepUpRate(w http.ResponseWriter, r *http.Request, rl *rateLimiters, uid string) bool {
	if rateLimited(w, rl.stepUpPasswordIP, rl.clientIP(r)) {
		return false
	}
	return !rateLimited(w, rl.stepUpPasswordUser, uid)
}

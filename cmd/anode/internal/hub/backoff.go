// Package hub 是 anode 侧的节点连接客户端：把配置里的 server 解析成 /v1/node/stream、
// 用 WebSocket 收发 protocol 帧（含 ping 保活与硬心跳），断线后按有界指数退避重连。
// 它只管连接与收发：派发、租约、结果、emit 的权威判定都在中枢侧，hub 不重算任何一条。
package hub

import "github.com/zzjcool/anotify/cmd/anode/internal/backoff"

// ReconnectBackoff 是节点重连的默认曲线：1s 起、每次 ×2、封顶 30s、**无抖动**
// ——连接风暴的约束是「多节点同步重连」而不是单节点自身（#590）。
func ReconnectBackoff() backoff.Options { return backoff.Reconnect() }

// Package archtest 按 .anotify/modules.json 的 importAllow 与 go list 的真实 import 关系做双向对账（#1164）。
package archtest

import "github.com/zzjcool/anotify/internal/decisions"

var DecisionImplementations = decisions.Implementations

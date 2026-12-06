package server

import "strings"

// resolveModel 解析模型名协议（PLAN D6）：
//
//	分布式前缀： "[realm:]model"
//
// 取第一个 ":"，前段恰为 "cn"/"global" 才剥离；否则视为裸名，realm=cn、bare=原串。
// 大小写敏感（前缀必须是精确的小写枚举）。bare 即出站/选号/账本使用的裸模型名。
//
// 导出为 ResolveModel（cmd/server/main.go 粘性闭包需要），包内简写 resolveModel。
func resolveModel(model string) (realm, bare string) {
	idx := strings.IndexByte(model, ':')
	if idx < 0 {
		return "cn", resolveAlias(model)
	}
	prefix := model[:idx]
	if prefix != "cn" && prefix != "global" {
		return "cn", resolveAlias(model)
	}
	return prefix, resolveAlias(model[idx+1:])
}

// ResolveModel 是 resolveModel 的导出面（跨包调用）。
func ResolveModel(model string) (realm, bare string) { return resolveModel(model) }

// modelAliases 无点别名 → 正名（PLAN：客户端兼容）。
// 背景：WorkBuddy 客户端「测试连接」对模型名有本地格式校验，名字里带 "." 的
// （kimi-k3.1-pro、glm-5.3 等）会被直接判失败，请求根本发不到网关。网关侧为
// 这些模型额外暴露「点换横杠」的别名（/v1/models 同步列出），请求进来后在
// 选号/出站前重写回正名，对上游完全透明。
// 键不得与任何真实裸模型名冲突（真实名优先——只有查不到正名匹配时才该用别名，
// 本表键全部是不存在的名字，无碰撞）。
var modelAliases = map[string]string{
	// CN 域带点模型
	"glm-5-3":             "glm-5.3",
	"glm-5-2":             "glm-5.2",
	"glm-5-3-flash":       "glm-5.3-flash",
	"minimax-m3-1-flash":  "minimax-m3.1-flash",
	"deepseek-v4-1-flash": "deepseek-v4.1-flash",
	"kimi-k2-8-preview":   "kimi-k2.8-preview",
	"kimi-k3-1-pro":       "kimi-k3.1-pro",
	"mimo-v2-6-pro":       "mimo-v2.6-pro",
	"glm-5-4":             "glm-5.4",
	// global 域带点模型（bare 名与 CN 同口径，共用本表）
	"gpt-5-4":          "gpt-5.4",
	"gpt-5-5":          "gpt-5.5",
	"gpt-5-6":          "gpt-5.6",
	"gpt-5-6-sol":      "gpt-5.6-sol",
	"gpt-5-6-luna":     "gpt-5.6-luna",
	"gpt-5-6-terra":    "gpt-5.6-terra",
	"grok-4-7":         "grok-4.7",
	"gemini-3-8-flash": "gemini-3.8-flash",
	// 2026-12-06 上游新模型（gpt-6.1/6.2 系、kimi-k3.1-pro-highspeed、
	// deepseek-v4.1-flash-sg、enhance-1.0）
	"gpt-6-1-sol":             "gpt-6.1-sol",
	"gpt-6-1-terra":           "gpt-6.1-terra",
	"gpt-6-2-sol":             "gpt-6.2-sol",
	"gpt-6-2-astra":           "gpt-6.2-astra",
	"kimi-k3-1-pro-highspeed": "kimi-k3.1-pro-highspeed",
	"deepseek-v4-1-flash-sg":  "deepseek-v4.1-flash-sg",
	"enhance-1-0":             "enhance-1.0",
}

// AliasForModel 返回正名对应的无点别名；无别名（名字本不带点）返回空串。
// /v1/models 用它为带点模型追加别名条目。
func AliasForModel(canonical string) string {
	for alias, real := range modelAliases {
		if real == canonical {
			return alias
		}
	}
	return ""
}

// resolveAlias 把无点别名重写为正名；非别名原样返回。
func resolveAlias(bare string) string {
	if real, ok := modelAliases[bare]; ok {
		return real
	}
	return bare
}

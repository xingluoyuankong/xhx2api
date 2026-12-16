// bodyfix.go 出站请求体的「安全修正」。
//
// max_tokens 原样透传：不抬下限、不自动加额、不改造上游响应语义。客户端给
// 多少就是多少，输出 token 与请求里的 max_tokens 对得上——这是「对齐官网
// 调用方式」的硬要求（2026-12-16）。
//
// 仍然保留的修正只有两类：
//  1. 删掉上游不认的字段（title / temperature）；title 改走 Header。
//  2. 上游 400 报出参数约束时按报文修 body 重试（max_tokens 收进区间、采样
//     参数改成允许值或删字段），不换号不罚号。
//
// 边界：非数字不动、非法 JSON 原样返回（上游客户端自己会报错，网关不该多
// 一层改动）。
package server

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/rsfree/xhx2api/internal/prompt"
)

// smallBudgetThreshold 是「额度过小导致空流」的判据阈值（不再用于改写请求）。
// 低于它且上游一帧都不吐时，按预算不足处理、不罚号不换号。
const smallBudgetThreshold = 2048

// stripTurnTitle 把请求体里的 title 字段删掉。
//
// 网关会把它转成 X-RACCOON-Title 头（用于积分流水对账），但**不能留在 body 里**：
// 真号实测 raccoon-8c4485 对未声明字段是严格校验的，多一个 title 直接
// HTTP 500 "Unexpected keyword argument 'title'"（sn-* 系列反而会忽略）。
// 删掉字段不改变语义，只让上游看到它认识的形状。
func stripTurnTitle(body []byte) []byte {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	if _, ok := obj["title"]; !ok {
		return body
	}
	delete(obj, "title")
	raw, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return raw
}

// stripTemperature 摘掉出站请求里的 temperature。
//
// 为什么（2026-11-02 线上实测）：上游对思考型模型（sn-kimi-k3）只接受
// temperature=1，客户端带 0.7 这类默认值会被直接 HTTP 400
// "invalid temperature: only 1 is allowed for this model"。当天 28 条失败里
// 16 条是这个，而且下游把 400 当可重试，3 分钟连打 16 次、给 5 个号各记了
// 一次失败。温度对思考型模型本来不生效，与其维护「哪些模型只认 1」的名单
// （上游上新模型就会漏），不如一律不外发，让上游用自己的默认值。
//
// 代价：支持温度的普通模型（raccoon-*）也会退回上游默认温度。要恢复按模型
// 区分时，把这里改成按 body 里的 model 前缀判断即可。
func stripTemperature(body []byte) []byte {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	if _, ok := obj["temperature"]; !ok {
		return body
	}
	delete(obj, "temperature")
	raw, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return raw
}

// maxTokensRangeRe 从上游的参数校验报错里取「允许的输出额度区间」。
//
// 同一件事上游有两种文案，都得认（2026-11-02 线上实测）：
//
//	英文：Range of max_tokens should be [1, 131072]
//	中文：max_tokens参数非法：限制数值范围[1,131072]
//
// 区间按模型/版本会变（目录里的 max_output_tokens 是 100000，与校验上限
// 并不一致），硬编码会在上游改限后失效，所以按报错原文取。
var maxTokensRangeRe = regexp.MustCompile(`max_tokens[^\[\]]{0,40}\[\s*(\d+)\s*,\s*(\d+)\s*\]`)

// maxTokensRangeFromError 返回报错里的额度区间；不是这条报错就返回 0, 0。
func maxTokensRangeFromError(msg string) (lo, hi int) {
	m := maxTokensRangeRe.FindStringSubmatch(strings.ToLower(msg))
	if len(m) != 3 {
		return 0, 0
	}
	lo, err1 := strconv.Atoi(m[1])
	hi, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || hi <= 0 {
		return 0, 0
	}
	return lo, hi
}

// clampMaxTokens 把输出额度收进上游报错给出的 [lo, hi]。
//
// 只在 kind=client 的拒绝路径上按报文修一次：客户端填了超出区间或非法的值
// 时，收进合法范围，不放大（下限就是报文里的 lo，不再抬到 2048）。负数/0
// 收到 lo（通常 1），不发明比客户端要求更大的额度。
//
// changed=false 表示这条 body 里没有可修的字段，调用方不该重试（否则会拿
// 同一份 body 再吃一次同样的 400）。
func clampMaxTokens(body []byte, lo, hi int) (out []byte, changed bool) {
	if hi <= 0 && lo <= 0 {
		return body, false
	}
	floor := lo
	if floor <= 0 {
		floor = 1
	}
	if hi > 0 && floor > hi {
		floor = hi
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, false
	}
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		v, ok := obj[key].(float64)
		if !ok {
			continue
		}
		switch {
		case hi > 0 && v > float64(hi):
			obj[key] = float64(hi)
			changed = true
		case v < float64(floor):
			obj[key] = float64(floor)
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return raw, true
}

// samplingParamValueRe 从上游 400 文案里取采样参数的允许值。
//
// 只认白名单里的三个数值型采样参数（top_p / presence_penalty /
// frequency_penalty）：错误文案里出现的其它字段要么有专门处理（max_tokens），
// 要么网关不该猜一个值塞回去。
//
// 2026-12-15/16 线上原文（sn-kimi-k3-1-pro）：
//
//	`top_p` only 0.95 is allowed for this model Request id: ...
//	top_p must be 0.95 for this Kimi model
//	presence_penalty must be 0 for Kimi-K3.1-Pro
//	presence_penalty is fixed to 0 for this model, got 0.3
//	invalid presence_penalty: only 0 is allowed for this model
//	`frequency_penalty` only 0 is allowed for this model Request id: ...
//
// 参数名与约束词之间不含数字的惰性匹配跨过引号/冒号/等号/句子前缀；
// 约束词后紧跟的才是值（0.95 / 0），不会被 `got 0.3` 之类的尾注干扰。
var samplingParamValueRe = regexp.MustCompile(`\b(top_p|presence_penalty|frequency_penalty)\b[^0-9]{0,32}?(?:must be|is fixed to|only)\s+(-?[0-9]+(?:\.[0-9]+)?)`)

// samplingParamUnsupportedRe 认「该字段不被支持」→ 删掉字段、用上游默认。
//
// 2026-12-15 原文：
//
//	Parameter 'top_p'=1.0 is not supported for kimi-k3 model.
//	Parameter 'presence_penalty'=0.2999999999999998 is not supported for kimi-k3 model.
var samplingParamUnsupportedRe = regexp.MustCompile(`\b(top_p|presence_penalty|frequency_penalty)\b[^;]{0,48}?(?:is|are)\s+not\s+supported`)

// fixSamplingParamFromError 按上游 400 文案修正出站 body 里的采样参数，返回是否改动。
//
// 为什么不在出站前一律摘掉（对比 temperature）：top_p / presence_penalty /
// frequency_penalty 对普通模型仍生效，摘掉会改变非思考模型的采样分布；上游对
// 它们的约束只出现在 400 文案里（2026-12-16 线上实测 sn-kimi-k3-1-pro 要求
// top_p=0.95、presence_penalty=0、frequency_penalty=0，客户端带默认值直接 400，
// 12:00-13:20 共 71 条失败全砸在这上面）。
//
// 与 clampMaxTokens 同策：只在 kind=client 的拒绝路径上修 body、重试，不换号
// 不罚号。body 里没有该字段、已是允许值、或非数字时返回 changed=false，调用方
// 据此不再重试（避免拿同一份 body 反复撞同一条 400）。
func fixSamplingParamFromError(body []byte, msg string) ([]byte, bool) {
	lower := strings.ToLower(msg)
	want := map[string]string{}
	for _, m := range samplingParamValueRe.FindAllStringSubmatch(lower, -1) {
		if _, ok := want[m[1]]; !ok {
			want[m[1]] = m[2]
		}
	}
	del := map[string]bool{}
	for _, m := range samplingParamUnsupportedRe.FindAllStringSubmatch(lower, -1) {
		if _, ok := want[m[1]]; !ok {
			del[m[1]] = true
		}
	}
	if len(want) == 0 && len(del) == 0 {
		return body, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, false
	}
	changed := false
	for key, val := range want {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		var cur float64
		w, perr := strconv.ParseFloat(val, 64)
		if json.Unmarshal(raw, &cur) != nil || perr != nil || cur == w {
			continue
		}
		obj[key] = json.RawMessage(val)
		changed = true
	}
	for key := range del {
		if _, ok := obj[key]; ok {
			delete(obj, key)
			changed = true
		}
	}
	if !changed {
		return body, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return out, true
}

// outboundMaxTokens 取修正后出站体里的输出额度（三种字段名取最小正数，0 = 未设置）。
//
// 给「空流是不是客户端额度太小造成的」当判据：max_tokens 严格透传后，
// 思考型模型遇到很小的额度会直接吐空流（2026-12-16 线上实测：
// raccoon-090dd3 mt=16/300 零帧返回）。
func outboundMaxTokens(payload map[string]json.RawMessage) int {
	min := 0
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		raw := payload[key]
		if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
			continue
		}
		var n float64
		if json.Unmarshal(raw, &n) != nil || n <= 0 {
			continue
		}
		v := int(n)
		if min == 0 || v < min {
			min = v
		}
	}
	return min
}

// smallOutputBudget 报告客户端给的输出额度是否低于安全阈值（2048）。
// 低于它且上游吐不出任何帧时空流按「预算不足」处理，不当作账号/上游
// 故障去换号、罚号。它只影响故障归类，不改写出站请求。
func smallOutputBudget(payload map[string]json.RawMessage) bool {
	mt := outboundMaxTokens(payload)
	return mt > 0 && mt < smallBudgetThreshold
}

// prepareChatBody 在同一份 RawMessage 映射上完成出站修正，保留大型字段的原始字节。
func prepareChatBody(body []byte, payload map[string]json.RawMessage, changed bool, model string, opts prompt.Options) ([]byte, error) {
	var originalModel string
	if json.Unmarshal(payload["model"], &originalModel) != nil || originalModel != model {
		payload["model"], _ = json.Marshal(model)
		changed = true
	}
	if _, ok := payload["title"]; ok {
		delete(payload, "title")
		changed = true
	}
	if _, ok := payload["temperature"]; ok {
		delete(payload, "temperature")
		changed = true
	}
	if prompt.Normalize(opts.Mode) == prompt.ModeCustom {
		changed = applyCustomChatPrompt(payload, opts.Text) || changed
	}
	if !changed {
		return body, nil
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return body, err
	}
	return out, nil
}

func applyCustomChatPrompt(payload map[string]json.RawMessage, text string) bool {
	raw := payload["messages"]
	if len(raw) == 0 || raw[0] != '[' {
		return false
	}
	var messages []json.RawMessage
	if json.Unmarshal(raw, &messages) != nil {
		return false
	}
	out := make([]json.RawMessage, 0, len(messages)+1)
	if strings.TrimSpace(text) != "" {
		system, _ := json.Marshal(map[string]string{"role": "system", "content": text})
		out = append(out, system)
	}
	for _, msg := range messages {
		if msg[0] == '{' {
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(msg, &fields)
			var role string
			if json.Unmarshal(fields["role"], &role) == nil && role == "system" {
				continue
			}
		}
		out = append(out, msg)
	}
	payload["messages"], _ = json.Marshal(out)
	return true
}

package server

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/prompt"
)

// TestLiftMaxTokens 覆盖真号实测出来的那组边界（2026-10-26，sn-sensenova-6-8-flash）：
// max_tokens=512 时思考吃满预算、正文回空，768 起才稳定出正文。
func TestLiftMaxTokens(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want float64 // 期望的字段值；0 = 字段不该出现
	}{
		{"16 抬到下限", `{"max_tokens":16}`, 1024},
		{"512 也抬（实测仍不够）", `{"max_tokens":512}`, 1024},
		{"768 也抬（宁稳勿省）", `{"max_tokens":768}`, 1024},
		{"给够了不动", `{"max_tokens":4096}`, 4096},
		{"等于下限不动", `{"max_tokens":1024}`, 1024},
		{"没给就不发明", `{}`, 0},
		// 0/负数不是合法额度：上游一律 400（客户端常拿 -1 当「不限」），
		// 统一抬到下限，别把错甩回客户端。
		{"0 抬到下限", `{"max_tokens":0}`, 1024},
		{"负数抬到下限", `{"max_tokens":-1}`, 1024},
		{"responses 字段名也认", `{"max_output_tokens":16}`, 1024},
		{"chat 的 max_completion_tokens 也认", `{"max_completion_tokens":16}`, 1024},
		{"字符串不认（不是数字就不动）", `{"max_tokens":"16"}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := liftMaxTokens([]byte(tc.in), 1024)
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("输出不是 JSON: %v", err)
			}
			var v float64
			for _, k := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
				if f, ok := got[k].(float64); ok {
					v = f
				}
			}
			if v != tc.want {
				t.Fatalf("出站额度 = %v, want %v（输出 %s）", v, tc.want, out)
			}
			// 其他字段必须原样保留（不能因为抬额度把 messages 弄丢）。
			if tc.in == `{"max_tokens":16}` {
				if _, hasModel := got["model"]; hasModel {
					t.Fatal("不该凭空加字段")
				}
			}
		})
	}
}

func TestLiftMaxTokensDisabled(t *testing.T) {
	in := `{"max_tokens":16}`
	if out := liftMaxTokens([]byte(in), 0); string(out) != in {
		t.Fatalf("floor=0 应当原样返回，got %s", out)
	}
}

func TestLiftMaxTokensKeepsInvalidBody(t *testing.T) {
	in := "not json"
	if out := liftMaxTokens([]byte(in), 1024); string(out) != in {
		t.Fatalf("非法 JSON 被改动了: %s", out)
	}
}

func TestLiftMaxTokensPreservesOtherFields(t *testing.T) {
	in := `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"你好"}],"stream":true}`
	out := liftMaxTokens([]byte(in), 1024)
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "m" || got["stream"] != true {
		t.Fatalf("其他字段被改坏: %s", out)
	}
	msgs, ok := got["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("messages 丢了: %s", out)
	}
	if got["max_tokens"].(float64) != 1024 {
		t.Fatalf("max_tokens 没抬: %v", got["max_tokens"])
	}
}

// TestRaiseMaxTokensOnlyRaises 守卫「加额只抬不降」。
//
// 重试用例里最容易写错的就是「无条件把 max_tokens 设成 8192」——
// 客户端本来要 32768，被降成 8192 会直接截断回答。
func TestRaiseMaxTokensOnlyRaises(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string // 期望 max_tokens 的值
	}{
		{"小额度抬到 8192", `{"max_tokens":1024}`, "8192"},
		{"已更大则不动", `{"max_tokens":32768}`, "32768"},
		{"没给字段就补上", `{"messages":[]}`, "8192"},
		{"max_output_tokens 也认", `{"max_output_tokens":512}`, "8192"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := raiseMaxTokens([]byte(tc.in), 8192)
			var obj map[string]any
			if err := json.Unmarshal(out, &obj); err != nil {
				t.Fatalf("输出不是 JSON: %s", out)
			}
			got := obj["max_tokens"]
			if got == nil {
				got = obj["max_output_tokens"]
			}
			if fmt.Sprint(got) != tc.want {
				t.Fatalf("%s → max_tokens=%v，期望 %s", tc.in, got, tc.want)
			}
		})
	}
}

// TestStripTemperature 守「temperature 一律不外发」。
//
// 上游对 sn-kimi-k3 只接受 temperature=1，客户端带 0.7 直接 400；网关不做
// 逐模型白名单，统一摘掉（2026-11-02 线上 57% 的失败来自这一条）。
func TestStripTemperature(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool // 输出里是否还带 temperature
	}{
		{"0.7 摘掉", `{"model":"sn-kimi-k3","temperature":0.7}`, false},
		{"0 也摘掉（不判断值）", `{"temperature":0}`, false},
		{"1 也摘掉（统一形状）", `{"temperature":1}`, false},
		{"没给就不动", `{"model":"m"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := stripTemperature([]byte(tc.in))
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("输出不是 JSON: %s", out)
			}
			if _, ok := got["temperature"]; ok != tc.want {
				t.Fatalf("temperature 还在: %s", out)
			}
		})
	}
	// 其他字段不能丢：摘 temperature 不能把 messages/model 一起弄没。
	in := `{"model":"m","temperature":0.7,"stream":true,"messages":[{"role":"user","content":"你好"}]}`
	out := stripTemperature([]byte(in))
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "m" || got["stream"] != true {
		t.Fatalf("其他字段被改坏: %s", out)
	}
	if msgs, ok := got["messages"].([]any); !ok || len(msgs) != 1 {
		t.Fatalf("messages 丢了: %s", out)
	}
	// 非法 JSON 原样返回，网关不该多一层改动。
	if bad := "not json"; string(stripTemperature([]byte(bad))) != bad {
		t.Fatal("非法 JSON 被改动了")
	}
}

// TestMaxTokensRangeFromError 用的是线上原样报错（含前缀与 request_id）。
func TestMaxTokensRangeFromError(t *testing.T) {
	cases := []struct {
		msg    string
		lo, hi int
	}{
		{"upstream client (http 400): Range of max_tokens should be [1, 131072] (type: invalid_request_error) (request_id: chatcmpl-5f568a)", 1, 131072},
		{"upstream client (http 400): max_tokens参数非法：限制数值范围[1,131072] (type: ) (request_id: chatcmpl-789910005bb5)", 1, 131072},
		{"Range of max_tokens should be [1, 8192]", 1, 8192},
		{"range of max_tokens should be [ 2 , 4096 ]", 2, 4096},
		{"invalid temperature: only 1 is allowed for this model", 0, 0},
		{"", 0, 0},
	}
	for _, tc := range cases {
		lo, hi := maxTokensRangeFromError(tc.msg)
		if lo != tc.lo || hi != tc.hi {
			t.Fatalf("%q → [%d, %d], want [%d, %d]", tc.msg, lo, hi, tc.lo, tc.hi)
		}
	}
}

// TestClampMaxTokens 守「两端都收、区间内不动」。
//
// 负数/0 是客户端当「不限」用的写法，只收上界的话它们会照样 400；收到下限
// 时补到 defaultMinOutputTokens（给 1 个 token 等于空正文）。
func TestClampMaxTokens(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		lo, hi  int
		want    string
		changed bool
	}{
		{"超上限收到上限", `{"max_tokens":200000}`, 1, 131072, "131072", true},
		{"负数补到下限", `{"max_tokens":-1}`, 1, 131072, "2048", true},
		{"0 也补到下限", `{"max_tokens":0}`, 1, 131072, "2048", true},
		{"等于上限不动", `{"max_tokens":131072}`, 1, 131072, "131072", false},
		{"区间内不动", `{"max_tokens":4096}`, 1, 131072, "4096", false},
		{"没字段不动", `{"messages":[]}`, 1, 131072, "0", false},
		{"max_output_tokens 也收", `{"max_output_tokens":200000}`, 1, 131072, "131072", true},
		{"上限比下限小时贴上限", `{"max_tokens":5000}`, 1, 1024, "1024", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := clampMaxTokens([]byte(tc.in), tc.lo, tc.hi)
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v", changed, tc.changed)
			}
			var obj map[string]any
			if err := json.Unmarshal(out, &obj); err != nil {
				t.Fatalf("输出不是 JSON: %s", out)
			}
			var v float64
			for _, k := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
				if f, ok := obj[k].(float64); ok {
					v = f
				}
			}
			if fmt.Sprint(v) != tc.want {
				t.Fatalf("%s → %v, want %s", tc.in, v, tc.want)
			}
		})
	}
}

// TestApplyDefaultThinkingLevel 守「默认思考最高档」的注入规则：
// 没带档位才补最高档；客户端显式带 off/低档要尊重（保留关思考的出口）；
// 目录没声明支持（maxLevel 为空）不碰字段。
func TestApplyDefaultThinkingLevel(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		maxLevel string
		want     any // nil = 字段不该出现
	}{
		{"没带字段补最高档", `{"model":"m","messages":[]}`, "level_5", "level_5"},
		{"显式 off 尊重客户端", `{"raccoon_thinking_level":"off"}`, "level_5", "off"},
		{"显式低档尊重客户端", `{"raccoon_thinking_level":"level_1"}`, "level_5", "level_1"},
		{"空串按未指定处理", `{"raccoon_thinking_level":""}`, "level_5", "level_5"},
		{"模型不支持时不动", `{"model":"m"}`, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := applyDefaultThinkingLevel([]byte(tc.in), tc.maxLevel)
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("输出不是 JSON: %v", err)
			}
			v, has := got["raccoon_thinking_level"]
			if tc.want == nil {
				if has {
					t.Fatalf("不该注入 raccoon_thinking_level: %s", out)
				}
				return
			}
			if !has || v != tc.want {
				t.Fatalf("raccoon_thinking_level = %v (has=%v), want %v", v, has, tc.want)
			}
		})
	}
}

func TestApplyDefaultThinkingLevelKeepsInvalidBody(t *testing.T) {
	in := "not json"
	if out := applyDefaultThinkingLevel([]byte(in), "level_5"); string(out) != in {
		t.Fatalf("非法 JSON 被改动了: %s", out)
	}
}

func TestPrepareChatBodyMatchesSequentialTransforms(t *testing.T) {
	messages := `[{"role":"system","content":"old"},{"role":"user","content":"` + strings.Repeat("long context ", 8192) + `"}]`
	for _, tc := range []struct {
		name, body, model, thinking string
		opts                        prompt.Options
		unchanged                   bool
	}{
		{"all fixes", `{"model":"alias","title":"bill","temperature":0.7,"max_tokens":-1,"max_completion_tokens":0,"max_output_tokens":16,"raccoon_thinking_level":"  ","messages":` + messages + `}`, "upstream", "level_5", prompt.Options{}, false},
		{"non-numbers", " { \"model\" : \"m\", \"max_tokens\": null, \"max_completion_tokens\": \"16\", \"max_output_tokens\": false, \"raccoon_thinking_level\": \"off\" }\n", "m", "level_5", prompt.Options{}, true},
		{"custom prompt", `{"model":"alias","messages":` + messages + `,"tools":[{"type":"function"}]}`, "m", "", prompt.Options{Mode: " CUSTOM ", Text: "replacement"}, false},
		{"custom removes system", `{"model":"m","messages":[{"role":"system","content":"old"}]}`, "m", "", prompt.Options{Mode: "custom"}, false},
		{"custom leaves null messages", `{"model":"m","messages":null,"input":"fallback"}`, "m", "", prompt.Options{Mode: "custom", Text: "replacement"}, true},
		{"duplicate fields", `{"model":"m","stream":true,"stream":null,"raccoon_thinking_level":"level_1"}`, "m", "level_5", prompt.Options{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			_, payload, repeated, err := decodeChatBody(body)
			if err != nil {
				t.Fatal(err)
			}
			got, err := prepareChatBody(body, payload, repeated, tc.model, 1024, tc.thinking, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := prompt.Apply(body, tc.opts)
			want, err = rewriteModel(want, tc.model)
			if err != nil {
				t.Fatal(err)
			}
			want = applyDefaultThinkingLevel(liftMaxTokens(stripTemperature(stripTurnTitle(want)), 1024), tc.thinking)
			var gotJSON, wantJSON any
			if json.Unmarshal(got, &gotJSON) != nil || json.Unmarshal(want, &wantJSON) != nil || !reflect.DeepEqual(gotJSON, wantJSON) {
				t.Fatal("combined body differs from sequential transforms")
			}
			if tc.unchanged && string(got) != tc.body {
				t.Fatal("unchanged body was rewritten")
			}
			if tc.name == "all fixes" && string(payload["messages"]) != messages {
				t.Fatal("messages were rebuilt")
			}
		})
	}
}

func TestDecodeChatBodyMatchesProbe(t *testing.T) {
	for _, body := range []string{
		`{"stream":true,"STREAM":null,"Model":" a ","title":"bill","tools":[{}]}`,
		`{"model":42,"model":"m","stream":"bad"}`, `{"title":[]}`, `{"stream":"true"}`,
		`{"model":"m",}`, `{"model":}`, `[]`, `null`, `{}` + "\u00a0",
	} {
		want, wantErr := parseChatProbe([]byte(body))
		got, _, _, err := decodeChatBody([]byte(body))
		if got != want || fmt.Sprint(err) != fmt.Sprint(wantErr) {
			t.Errorf("%q: got %+v / %v, want %+v / %v", body, got, err, want, wantErr)
		}
	}
}

func TestPrepareChatBodyPreservesLargeInteger(t *testing.T) {
	body := []byte(`{"model":"alias","max_tokens":1,"messages":[{"role":"user","content":9007199254740993}]}`)
	_, payload, repeated, err := decodeChatBody(body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := prepareChatBody(body, payload, repeated, "m", 1024, "level_5", prompt.Options{})
	if err != nil || !strings.Contains(string(got), "9007199254740993") {
		t.Fatalf("large integer lost: %s, %v", got, err)
	}
}

// TestFixSamplingParamFromError 覆盖 2026-12-15/16 线上 sn-kimi-k3-1-pro 的
// top_p / presence_penalty / frequency_penalty 400 文案（含外层 JSON 包装）。
func TestFixSamplingParamFromError(t *testing.T) {
	notSupported := `upstream client (http 400): {"error":{"code":"400","message":"Parameter 'top_p'=1.0 is not supported for kimi-k3 model.","param":null,"type":"invalid_request_error"}}`
	onlyAllowed := "upstream client (http 400): {\"error\":{\"code\":\"400\",\"message\":\"`top_p` only 0.95 is allowed for this model Request id: 02179733478739745323167f444566161ccbd236f48bec5c37018\"}}"
	topPMustBe := `upstream client (http 400): {"error":{"code":"400","message":"top_p must be 0.95 for this Kimi model   (type: invalid_request_error) (request_id: chatcmpl-4c01bab1b4c54c30b4dde5331d7213e9)","param":null,"type":"invalid_request_error"}}`
	topPMustBeTrace := `upstream client (http 400): {"error":{"message":"msg: top_p must be 0.95 for kimi-k3.1-pro trace_id: ed2f2c91cf77edad5dd5d3d54846a490 (type: invalid_request_error)"}}`
	presenceFixed := `upstream client (http 400): {"error":{"code":"400","message":"presence_penalty is fixed to 0 for this model, got 0.3  x-request-id: 20261216131024-ee961744-b419-412c-8639-53f68638c78a (type: invalid_request_error)"}}`
	presenceMustBe := `upstream client (http 400): {"error":{"code":"400","message":"presence_penalty must be 0 for Kimi-K3.1-Pro (type: invalid_request_error) (request_id: chatcmpl-5aa9a902bd734ba2953add72dc66fa9a)"}}`
	presenceOnly := `upstream client (http 400): {"error":{"code":"400","message":"invalid presence_penalty: only 0 is allowed for this model (type: invalid_request_error)"}}`
	presenceUnsupported := `upstream client (http 400): {"error":{"code":"400","message":"Parameter 'presence_penalty'=0.2999999999999998 is not supported for kimi-k3 model.","param":null,"type":"invalid_request_error"}}`
	frequencyOnly := "upstream client (http 400): {\"error\":{\"code\":\"400\",\"message\":\"`frequency_penalty` only 0 is allowed for this model Request id: 02179733478739745323167f444566161ccbd236f48bec5c37018 (type: BadRequest)\"}}"

	cases := []struct {
		name, body, msg, want string
		changed               bool
	}{
		{"top_p 不支持则删掉", `{"model":"m","top_p":1.0,"messages":[]}`, notSupported, `{"messages":[],"model":"m"}`, true},
		{"top_p 只允许 0.95 则改成 0.95", `{"model":"m","top_p":0.8,"messages":[]}`, onlyAllowed, `{"messages":[],"model":"m","top_p":0.95}`, true},
		{"top_p must be 0.95", `{"model":"m","top_p":0.8,"messages":[]}`, topPMustBe, `{"messages":[],"model":"m","top_p":0.95}`, true},
		{"top_p must be 0.95（trace_id 前缀）", `{"model":"m","top_p":0.8}`, topPMustBeTrace, `{"model":"m","top_p":0.95}`, true},
		{"presence_penalty fixed to 0", `{"model":"m","presence_penalty":0.3,"messages":[]}`, presenceFixed, `{"messages":[],"model":"m","presence_penalty":0}`, true},
		{"presence_penalty must be 0", `{"model":"m","presence_penalty":0.3}`, presenceMustBe, `{"model":"m","presence_penalty":0}`, true},
		{"presence_penalty only 0 is allowed", `{"model":"m","presence_penalty":0.3}`, presenceOnly, `{"model":"m","presence_penalty":0}`, true},
		{"presence_penalty 不支持则删掉", `{"model":"m","presence_penalty":0.3,"messages":[]}`, presenceUnsupported, `{"messages":[],"model":"m"}`, true},
		{"frequency_penalty only 0 is allowed", `{"model":"m","frequency_penalty":0.3,"messages":[]}`, frequencyOnly, `{"messages":[],"model":"m","frequency_penalty":0}`, true},
		{"已是允许值不重试", `{"model":"m","top_p":0.95}`, onlyAllowed, ``, false},
		{"presence_penalty 已是 0 不重试", `{"model":"m","presence_penalty":0}`, presenceFixed, ``, false},
		{"body 没有 top_p 不重试", `{"model":"m","messages":[]}`, notSupported, ``, false},
		{"body 没有 presence_penalty 不重试", `{"model":"m","messages":[]}`, presenceMustBe, ``, false},
		{"无关报错不动", `{"model":"m","top_p":1.0}`, `{"error":{"message":"missing model field"}}`, ``, false},
		{"top_p 非数字不动", `{"model":"m","top_p":"1.0"}`, onlyAllowed, ``, false},
		{"白名单之外的参数不动", `{"model":"m","stop":["x"]}`, `stop sequences are not supported for this model`, ``, false},
		{"非法 body 不动", `not json`, notSupported, ``, false},
		{"大小写不敏感", `{"top_p":1}`, `Parameter 'TOP_P'=1.0 is not supported`, `{}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := fixSamplingParamFromError([]byte(tc.body), tc.msg)
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v（输出 %s）", changed, tc.changed, out)
			}
			if !changed {
				if string(out) != tc.body {
					t.Fatalf("未改动时应原样返回，got %s", out)
				}
				return
			}
			if !jsonEqual(out, []byte(tc.want)) {
				t.Fatalf("输出 = %s, want 等价于 %s", out, tc.want)
			}
		})
	}
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

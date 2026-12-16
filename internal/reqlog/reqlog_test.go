package reqlog

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMetricsCacheRate(t *testing.T) {
	r := New(Config{RingSize: 8})
	r.Begin()
	r.Record(Event{Status: 200, Total: 1010, CacheHitTokens: 800, CacheMissTokens: 200})
	r.Begin()
	r.Record(Event{Status: 200, Total: 505, CacheMissTokens: 500})
	r.Begin()
	r.Record(Event{Status: 200, Total: 11}) // 无缓存维度：不进分母

	m := r.Metrics()
	if m.CacheHitTokens != 800 || m.CacheMissTokens != 700 {
		t.Fatalf("cache tokens = %d/%d", m.CacheHitTokens, m.CacheMissTokens)
	}
	if m.CacheHitRate != 53.3 {
		t.Fatalf("cache rate = %v，期望 53.3", m.CacheHitRate)
	}
	evs := r.Recent(3)
	if len(evs) != 3 || evs[0].CacheHitTokens != 0 || evs[0].CacheMissTokens != 0 {
		t.Fatalf("recent 事件缓存字段不对: %+v", evs)
	}
	if evs[1].CacheHitTokens != 0 || evs[1].CacheMissTokens != 500 {
		t.Fatalf("recent[1] 缓存字段不对: %+v", evs[1])
	}
	if evs[2].CacheHitTokens != 800 || evs[2].CacheMissTokens != 200 {
		t.Fatalf("recent[2] 缓存字段不对: %+v", evs[2])
	}

	r.Reset()
	if got := r.Metrics(); got.CacheHitTokens != 0 || got.CacheMissTokens != 0 || got.CacheHitRate != 0 {
		t.Fatalf("Reset 后缓存指标没清零: %+v", got)
	}
}

func TestMetricsLatencyWindow(t *testing.T) {
	r := New(Config{RingSize: 8})
	check := func(avg, p50, p95 int64) {
		t.Helper()
		m := r.Metrics()
		if m.LatencyAvg != avg || m.LatencyP50 != p50 || m.LatencyP95 != p95 {
			t.Fatalf("avg/p50/p95 = %d/%d/%d, want %d/%d/%d", m.LatencyAvg, m.LatencyP50, m.LatencyP95, avg, p50, p95)
		}
		if (m.RPM > 0) != (m.Total > 0) {
			t.Fatalf("RPM = %v with total %d", m.RPM, m.Total)
		}
	}
	check(0, 0, 0)
	r.Record(Event{DurationMS: -1})
	r.Record(Event{DurationMS: 0})
	check(0, 0, 0)
	for i := int64(520); i > 0; i-- {
		r.Record(Event{DurationMS: i})
	}
	r.Record(Event{DurationMS: 0})
	check(256, 257, 487)
	r.Reset()
	check(0, 0, 0)
	r.Record(Event{DurationMS: 42})
	check(42, 42, 42)
}

func TestErrorStatsAggregatesByTemplate(t *testing.T) {
	r := New(Config{RingSize: 16})
	t1 := time.Date(2026, 12, 16, 15, 42, 33, 0, time.Local)
	t2 := t1.Add(2 * time.Minute)
	t3 := t2.Add(10 * time.Second)
	msg := func(reqID, chatID string) string {
		return `upstream client (http 400): {"error":{"code":"400","message":"请求参数有误：Parameter 'top_p' is immutable for kimi_k3 and must be 0.95 (thinking mode). Got 1.0。请按提示修改后重试。 (code: invalid_request, request id: ` + reqID + `)  (type: invalid_request_error) (request_id: ` + chatID + `)"}}`
	}
	r.Begin()
	r.Record(Event{ID: "req_1", Time: t1, Model: "sn-kimi-k3-1-pro", Status: 400, ErrorKind: "client",
		Error: msg("2026121607422693235084926248298tHk5fkIZ", "chatcmpl-e461d887d2b8414cafb0874e47b81d41")})
	r.Begin()
	r.Record(Event{ID: "req_2", Time: t2, Model: "sn-kimi-k3-1-pro", Status: 400, ErrorKind: "client",
		Error: msg("2026121608000000000000000000000abcdEFGH", "chatcmpl-11112222333344445555666677778888")})
	r.Begin()
	r.Record(Event{ID: "req_3", Time: t3, Model: "raccoon-090dd3", Status: 502, ErrorKind: "server",
		Error: `upstream server (http 502): bad gateway`})
	r.Begin()
	r.Record(Event{ID: "req_4", Time: t3, Model: "raccoon-090dd3", Status: 200, Total: 10}) // 成功不进错误分布

	snap := r.ErrorStats(0)
	if snap.TotalFailures != 3 || snap.Distinct != 2 {
		t.Fatalf("failures/distinct = %d/%d, want 3/2", snap.TotalFailures, snap.Distinct)
	}
	if snap.ByKind["client"] != 2 || snap.ByKind["server"] != 1 {
		t.Fatalf("by_kind = %+v", snap.ByKind)
	}
	if snap.ByStatus[400] != 2 || snap.ByStatus[502] != 1 {
		t.Fatalf("by_status = %+v", snap.ByStatus)
	}
	if len(snap.Top) != 2 {
		t.Fatalf("top = %d, want 2: %+v", len(snap.Top), snap.Top)
	}
	top := snap.Top[0]
	if top.Count != 2 || top.Kind != "client" || top.LastRequestID != "req_2" {
		t.Fatalf("top[0] = %+v", top)
	}
	if len(top.Models) != 1 || top.Models[0].Model != "sn-kimi-k3-1-pro" || top.Models[0].Count != 2 {
		t.Fatalf("top[0].models = %+v", top.Models)
	}
	if top.Template == "" || strings.Contains(top.Template, "e461d887") || strings.Contains(top.Template, "1111222233334444") {
		t.Fatalf("模板未归一化: %s", top.Template)
	}
	if !top.FirstSeen.Equal(t1) || !top.LastSeen.Equal(t2) {
		t.Fatalf("first/last = %v/%v", top.FirstSeen, top.LastSeen)
	}
	if !strings.Contains(top.Sample, "chatcmpl-11112222333344445555666677778888") {
		t.Fatalf("Sample 应保留最近一条完整原文: %s", top.Sample)
	}

	// top 限额
	if got := r.ErrorStats(1); len(got.Top) != 1 || got.Top[0].Count != 2 {
		t.Fatalf("top=1 结果不对: %+v", got.Top)
	}

	r.Reset()
	if got := r.ErrorStats(0); got.TotalFailures != 0 || len(got.Top) != 0 || len(got.ByKind) != 0 || len(got.ByStatus) != 0 {
		t.Fatalf("Reset 后错误分布没清: %+v", got)
	}
}

func TestNormalizeErrorText(t *testing.T) {
	cases := []struct {
		a, b string
		same bool
	}{
		{
			`x-request-id: 20261216131024-ee961744-b419-412c-8639-53f68638c78a (code 2013)`,
			`x-request-id: 20261217000000-aa961744-b419-412c-8639-53f68638c78a (code 2013)`,
			true,
		},
		{
			`request id: 2026121607422693235084926248298tHk5fkIZ and chatcmpl-e461d887d2b8414cafb0874e47b81d41`,
			`request id: 2026121609000000000000000000000zzzzzzzz and chatcmpl-1234567890abcdef1234567890abcdef`,
			true,
		},
		{
			`Parameter 'top_p'=1.0 is not supported for kimi-k3 model.`,
			`Parameter 'presence_penalty'=0.3 is not supported for kimi-k3 model.`,
			false,
		},
	}
	for _, tc := range cases {
		a, b := normalizeErrorText(tc.a), normalizeErrorText(tc.b)
		if (a == b) != tc.same {
			t.Fatalf("normalize(%q)=%q vs normalize(%q)=%q, same want %v", tc.a, a, tc.b, b, tc.same)
		}
	}
	if got := normalizeErrorText(""); got != "" {
		t.Fatalf("空串归一化 = %q", got)
	}
	// raccoon-* 是模型名，不能被当成 request id 抹掉。
	if got := normalizeErrorText("model raccoon-090dd3 unavailable"); !strings.Contains(got, "raccoon-090dd3") {
		t.Fatalf("模型名被归一化误删: %q", got)
	}
	long := strings.Repeat("错", maxErrorTemplateRunes+20)
	if got := normalizeErrorText(long); len([]rune(got)) != maxErrorTemplateRunes+1 {
		t.Fatalf("长模板截断后 rune 数 = %d", len([]rune(got)))
	}
}

func TestErrorStatsBoundsGroupCount(t *testing.T) {
	r := New(Config{RingSize: 8})
	for i := 0; i < maxErrorGroups+5; i++ {
		r.Begin()
		r.Record(Event{Status: 500, ErrorKind: "server", Error: "unique error #" + string(rune('a'+i%26)) + "-" + strings.Repeat("x", 20) + "-" + strconv.Itoa(i)})
	}
	snap := r.ErrorStats(0)
	if snap.TotalFailures != int64(maxErrorGroups+5) {
		t.Fatalf("total failures = %d", snap.TotalFailures)
	}
	if len(snap.Top) != maxErrorGroups+1 {
		t.Fatalf("分组数 = %d, want %d（含溢出桶）", len(snap.Top), maxErrorGroups+1)
	}
	var overflow ErrorBucket
	for _, b := range snap.Top {
		if b.Template == errorOverflowTemplate {
			overflow = b
		}
	}
	if overflow.Count != 5 {
		t.Fatalf("溢出桶计数 = %d, want 5", overflow.Count)
	}
}

func TestMetricsModelCache(t *testing.T) {
	r := New(Config{RingSize: 8})
	r.Record(Event{Status: 200, Model: "m-a", Total: 100, CacheHitTokens: 60, CacheMissTokens: 40})
	r.Record(Event{Status: 200, Model: "m-a", Total: 50, CacheMissTokens: 50})
	m := r.Metrics()
	mm := m.ByModel["m-a"]
	if mm == nil || mm.CacheHitTokens != 60 || mm.CacheMissTokens != 90 || mm.CacheHitRate != 40 {
		t.Fatalf("ByModel cache = %+v", mm)
	}
}

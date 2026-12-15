package reqlog

import "testing"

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

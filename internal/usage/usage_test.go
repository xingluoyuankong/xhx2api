package usage

import (
	"path/filepath"
	"testing"
	"time"
)

func TestRecorderAggregatesCache(t *testing.T) {
	r := New("")
	day := time.Date(2026, 12, 15, 10, 0, 0, 0, time.Local)
	r.Record(Event{Time: day, UID: "u1", Account: "A", Prompt: 1000, Completion: 10, Total: 1010,
		CacheHitTokens: 800, CacheMissTokens: 200})
	r.Record(Event{Time: day, UID: "u2", Account: "B", Prompt: 500, Completion: 5, Total: 505,
		CacheHitTokens: 0, CacheMissTokens: 500})
	// 没有缓存维度的请求不参与命中率分母。
	r.Record(Event{Time: day, UID: "u2", Account: "B", Prompt: 10, Completion: 1, Total: 11})

	snap := r.Snapshot()
	if snap.Lifetime.CacheHitTokens != 800 || snap.Lifetime.CacheMissTokens != 700 {
		t.Fatalf("lifetime cache = %d/%d", snap.Lifetime.CacheHitTokens, snap.Lifetime.CacheMissTokens)
	}
	if snap.Lifetime.CacheHitRate != 53.3 {
		t.Fatalf("lifetime rate = %v，期望 53.3", snap.Lifetime.CacheHitRate)
	}
	if len(snap.Accounts) != 2 {
		t.Fatalf("accounts = %d", len(snap.Accounts))
	}
	var u1, u2 AccountStat
	for _, a := range snap.Accounts {
		switch a.UID {
		case "u1":
			u1 = a
		case "u2":
			u2 = a
		}
	}
	if u1.CacheHitRate != 80 || u2.CacheHitRate != 0 {
		t.Fatalf("account rates = u1 %v / u2 %v", u1.CacheHitRate, u2.CacheHitRate)
	}
	if len(snap.Days) != 1 || snap.Days[0].CacheHitTokens != 800 || snap.Days[0].CacheMissTokens != 700 || snap.Days[0].CacheHitRate != 53.3 {
		t.Fatalf("day cache = %+v", snap.Days)
	}
}

func TestRecorderCachePersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)
	r.Record(Event{UID: "u1", Prompt: 100, Completion: 1, Total: 101, CacheHitTokens: 60, CacheMissTokens: 40})
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded := New(path).Snapshot()
	if reloaded.Lifetime.CacheHitTokens != 60 || reloaded.Lifetime.CacheMissTokens != 40 || reloaded.Lifetime.CacheHitRate != 60 {
		t.Fatalf("reloaded lifetime = %+v", reloaded.Lifetime)
	}
}

package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// schedulerFor 与 newScheduler 相同，但允许传入自定义上游桩。
func schedulerFor(t *testing.T, up *upstream.Client, uids ...string) (*Scheduler, *pool.Pool) {
	t.Helper()
	p := pool.New(pool.Config{StateFile: ""})
	dir := t.TempDir()
	auths := make([]*auth.Auth, 0, len(uids))
	for _, uid := range uids {
		a := &auth.Auth{Data: auth.Data{
			UID: uid, Nickname: "号-" + uid, AccessToken: "tok-" + uid,
			ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(),
		}}
		a.FilePath = dir + "/" + auth.FileNameFor(uid)
		auths = append(auths, a)
	}
	p.SyncToDir(auths)
	return New(p, up, Config{}), p
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// fakeClaimUpstream 模拟「新版每日领取」上游；status 控制 setting_info 返回 claimable/claimed。
func fakeClaimUpstream(t *testing.T, status string) *upstream.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"available_points": 300, "daily_points": 300, "monthly_points": 0, "reward_points": 0, "topup_points": 0,
		}})
	})
	mux.HandleFunc("/api/web/points/v1/bills", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"items": []any{}}})
	})
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"daily_point_claim": map[string]any{"enabled": true, "status": status, "points": 300},
		}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim/prepare", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"claim_token": "ct-1", "points": 300}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["captcha_param"] == "" {
			t.Errorf("daily-claim 缺少 captcha_param")
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })
	return up
}

// TestCheckinAutoDailyClaim：claimable 时自动 prepare→过验证码→提交，成功记为 ok。
func TestCheckinAutoDailyClaim(t *testing.T) {
	oldMint := mintCaptchaParam
	var mintCalls atomic.Int64
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		mintCalls.Add(1)
		return `{"sceneId":"1pkmy0x3","certifyId":"x"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	up := fakeClaimUpstream(t, "claimable")
	s, p := schedulerFor(t, up, "5001")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("5001"))
	if out.Status != "ok" {
		t.Fatalf("claimable 应自动领取成功，实得 %+v", out)
	}
	if mintCalls.Load() != 1 {
		t.Fatalf("应调用一次验证码铸造，实得 %d", mintCalls.Load())
	}
	if !strings.Contains(out.Message, "领取成功") {
		t.Fatalf("文案应说明领取成功: %s", out.Message)
	}
}

// TestCheckinAutoDailyClaimClaimedSkipsBrowser：status=claimed 时直接记 ok，不启动浏览器。
func TestCheckinAutoDailyClaimAlreadyClaimed(t *testing.T) {
	oldMint := mintCaptchaParam
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		t.Fatal("claimed 状态不应调用验证码铸造")
		return "", nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	up := fakeClaimUpstream(t, "claimed")
	s, p := schedulerFor(t, up, "5002")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("5002"))
	if out.Status != "ok" {
		t.Fatalf("claimed 应记 ok: %+v", out)
	}
	if !strings.Contains(out.Message, "已领") {
		t.Fatalf("文案应说明已领取: %s", out.Message)
	}
}

// TestCheckinAutoDailyClaimCaptchaRetry：首次票据被拒后换新票据重试并成功。
func TestCheckinAutoDailyClaimCaptchaRetry(t *testing.T) {
	oldMint := mintCaptchaParam
	var mintCalls atomic.Int64
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		n := mintCalls.Add(1)
		if n == 1 {
			return `{"retry":1}`, nil
		}
		return `{"retry":2}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	// 直接构造一个总是 1000201 再成功的 mux 太绕；改为验证失败路径的文案清晰即可：
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"available_points": 1}})
	})
	mux.HandleFunc("/api/web/points/v1/bills", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"items": []any{}}})
	})
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"daily_point_claim": map[string]any{"enabled": true, "status": "claimable", "points": 300},
		}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim/prepare", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"claim_token": "ct", "points": 300}})
	})
	var attempts atomic.Int64
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			writeJSON(w, map[string]any{"code": 1000201, "message": "captcha_invalid"})
			return
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	s, p := schedulerFor(t, up, "5003")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("5003"))
	if out.Status != "ok" {
		t.Fatalf("首次票据被拒应换票重试成功: %+v", out)
	}
	if mintCalls.Load() != 2 || attempts.Load() != 2 {
		t.Fatalf("应铸造两次验证码并提交两次，实得 mint=%d claim=%d", mintCalls.Load(), attempts.Load())
	}
}

// TestWinterJobResultCounts：winterAll 的不同结果要正确归到 ok/skipped/failed。
func TestWinterJobResultCounts(t *testing.T) {
	today := time.Now().In(shanghai()).Format("2006-01-02")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/community/v1/activities/2026-winter/checkin/calendar", func(w http.ResponseWriter, r *http.Request) {
		uid := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		switch uid {
		case "4001": // 不活跃 → skipped
			writeJSON(w, map[string]any{"biz_code": "success", "data": map[string]any{"activity_status": "ended", "cycles": []any{}}})
		case "4002": // 今天已打卡 → ok（already 计成功）
			writeJSON(w, map[string]any{"biz_code": "success", "data": map[string]any{
				"activity_status": "active",
				"cycles":          []any{map[string]any{"days": []any{map[string]any{"date": today, "status": "checked_auto"}}}},
			}})
		default: // 4003：今天要打卡，但 consent 500 → failed
			writeJSON(w, map[string]any{"biz_code": "success", "data": map[string]any{
				"activity_status": "active",
				"cycles":          []any{map[string]any{"days": []any{map[string]any{"date": today, "status": "today"}}}},
			}})
		}
	})
	mux.HandleFunc("/api/web/community/v1/winter/consent", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]any{"code": 404}) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetCommunityBase(srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	s, _ := schedulerFor(t, up, "4001", "4002", "4003")
	s.Configure(func(c *Config) { c.Concurrency = 1 })
	res := s.WinterCheckinAll(context.Background())
	if res.OK != 1 || res.Skipped != 1 || res.Failed != 1 {
		t.Fatalf("计数不对: ok=%d skipped=%d failed=%d details=%v", res.OK, res.Skipped, res.Failed, res.Details)
	}
}

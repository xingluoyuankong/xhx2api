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
	"github.com/rsfree/xhx2api/internal/upstream"
)

func testUpstream(t *testing.T, base string) *upstream.Client {
	t.Helper()
	up := upstream.New()
	up.SetAgentHosts(base+"/api/web/llm/v2", base+"/api/web/auth/v1")
	up.SetAPIHosts(base+"/api/web/points/v1", base)
	up.SetPersistHook(func(*auth.Auth) error { return nil })
	return up
}

// TestCheckinManualWhenCaptchaMintFails：自动过验证失败不是普通失败，要标成
// manual 并记下待手动标记（面板据此给出内嵌浏览器入口）。
func TestCheckinManualWhenCaptchaMintFails(t *testing.T) {
	oldMint := mintCaptchaParam
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		return "", errFake("验证码未弹出滑块")
	}
	defer func() { mintCaptchaParam = oldMint }()

	up := fakeClaimUpstream(t, "claimable")
	s, p := schedulerFor(t, up, "8101")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("8101"))
	if out.Status != "manual" {
		t.Fatalf("验证码失败应标 manual，实得 %+v", out)
	}
	if !strings.Contains(out.Message, "内嵌浏览器") {
		t.Fatalf("文案应指引用户去内嵌浏览器手动完成: %s", out.Message)
	}
	pending := s.ManualClaimPending()
	if pending["8101"] == "" {
		t.Fatalf("应记下待手动标记，实得 %v", pending)
	}
	// 批量签到：manual 计入 Failed 且单独计数 Manual。
	res := s.CheckinAll(context.Background())
	if res.Manual != 1 || res.Failed != 1 {
		t.Fatalf("批量签到应计入 Failed 且 Manual=1: %+v", res)
	}
}

// TestCheckinManualWhenCaptchaRejected：两次票据都被上游判 captcha_invalid
// 时同样转 manual（而不是普通 failed）。
func TestCheckinManualWhenCaptchaRejected(t *testing.T) {
	oldMint := mintCaptchaParam
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		return `{"sceneId":"1pkmy0x3","certifyId":"x"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"available_points": 0}})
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
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"code": 1000201, "message": "captcha_invalid"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := testUpstream(t, srv.URL)

	s, p := schedulerFor(t, up, "8102")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true })
	out := s.CheckinAccount(context.Background(), p.AuthByUID("8102"))
	if out.Status != "manual" {
		t.Fatalf("票据被拒应标 manual，实得 %+v", out)
	}
	if s.ManualClaimPending()["8102"] == "" {
		t.Fatal("应记下待手动标记")
	}
}

// TestManualDailyClaimSuccess：手动拿到票据后 prepare → submit 成功，清掉
// 待手动标记、写签到、当天不再自动重领；租约归还可再次占用闸门。
func TestManualDailyClaimSuccess(t *testing.T) {
	up := fakeClaimUpstream(t, "claimable")
	s, p := schedulerFor(t, up, "8201")
	s.Configure(func(c *Config) { c.DailyClaimEnabled = true; c.DailyClaimMinInterval = 0 })
	s.noteManualClaim("8201", "自动过验证失败")

	lease, err := s.BeginManualClaim("8201")
	if err != nil {
		t.Fatalf("BeginManualClaim: %v", err)
	}
	out, retry := s.ManualDailyClaim(context.Background(), lease, `{"sceneId":"1pkmy0x3","certifyId":"manual"}`)
	if out.Status != "ok" || retry {
		t.Fatalf("手动领取应成功: out=%+v retry=%v", out, retry)
	}
	if !strings.Contains(out.Message, "领取成功") {
		t.Fatalf("文案应说明领取成功: %s", out.Message)
	}
	if len(s.ManualClaimPending()) != 0 {
		t.Fatalf("成功后应清掉待手动标记: %v", s.ManualClaimPending())
	}
	entry, _ := p.Get("8201")
	if entry.CheckedInAt == "" {
		t.Fatal("成功后应写入今日签到标记")
	}
	if entry.Credits != 300 {
		t.Fatalf("领取后应刷新余额快照，实得 %d", entry.Credits)
	}
	// 当天已 done：再调用自动领取直接跳过、不再开浏览器。
	oldMint := mintCaptchaParam
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		t.Fatal("当天已领后不应再铸造验证码")
		return "", nil
	}
	defer func() { mintCaptchaParam = oldMint }()
	if oc := s.ClaimDailyFor(context.Background(), p.AuthByUID("8201")); oc.Status != "skipped" {
		t.Fatalf("当天已领后应跳过，实得 %+v", oc)
	}
	// 归还租约后闸门应可再次占用（幂等 Release 不多还信号量）。
	lease.Release()
	lease.Release()
	lease2, err := s.BeginManualClaim("8201")
	if err != nil {
		t.Fatalf("Release 后应能再次占用闸门: %v", err)
	}
	lease2.Release()
}

// TestManualDailyClaimRetriesOnCaptchaInvalid：上游第一次判票据无效时返回
// retry=true（前端重新加载页面再拖），第二次成功。
func TestManualDailyClaimRetriesOnCaptchaInvalid(t *testing.T) {
	var submits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"available_points": 300}})
	})
	mux.HandleFunc("/api/web/office/v3/setting_info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"daily_point_claim": map[string]any{"enabled": true, "status": "claimable", "points": 300},
		}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim/prepare", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"claim_token": "ct", "points": 300}})
	})
	mux.HandleFunc("/api/web/points/v2/daily-claim", func(w http.ResponseWriter, r *http.Request) {
		if submits.Add(1) == 1 {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["captcha_param"] == "" {
				t.Error("提交缺少 captcha_param")
			}
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"code": 1000201, "message": "captcha_invalid"})
			return
		}
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"status": "claimed"}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	up := testUpstream(t, srv.URL)

	s, _ := schedulerFor(t, up, "8202")
	lease, err := s.BeginManualClaim("8202")
	if err != nil {
		t.Fatalf("BeginManualClaim: %v", err)
	}
	defer lease.Release()
	out1, retry1 := s.ManualDailyClaim(context.Background(), lease, `{"certifyId":"bad"}`)
	if out1.Status != "failed" || !retry1 {
		t.Fatalf("票据被拒应返回 retry=true: out=%+v retry=%v", out1, retry1)
	}
	out2, retry2 := s.ManualDailyClaim(context.Background(), lease, `{"certifyId":"good"}`)
	if out2.Status != "ok" || retry2 {
		t.Fatalf("第二次应成功: out=%+v retry=%v", out2, retry2)
	}
}

// TestManualClaimBlocksAutoMintAndSingleSession：手动会话占着闸门期间，
// 其他手动会话与自动验证码铸造都快速失败/跳过，不会并发开第二个浏览器。
func TestManualClaimBlocksAutoMintAndSingleSession(t *testing.T) {
	oldMint := mintCaptchaParam
	var mintCalls atomic.Int64
	mintCaptchaParam = func(ctx context.Context, browserPath string) (string, error) {
		mintCalls.Add(1)
		return `{"sceneId":"1pkmy0x3","certifyId":"auto"}`, nil
	}
	defer func() { mintCaptchaParam = oldMint }()

	up := fakeClaimUpstream(t, "claimable")
	s, _ := schedulerFor(t, up, "8301", "8302")
	s.Configure(func(c *Config) { c.DailyClaimMinInterval = 0 })

	lease, err := s.BeginManualClaim("8301")
	if err != nil {
		t.Fatalf("BeginManualClaim: %v", err)
	}
	if _, err := s.BeginManualClaim("8301"); err == nil {
		t.Fatal("同一账号不能同时开两个领取动作")
	}
	if _, err := s.BeginManualClaim("8302"); err == nil {
		t.Fatal("全局只允许一个验证码浏览器")
	}
	begin := time.Now()
	if _, err := s.mintCaptchaPaced(context.Background()); err != errManualCaptchaBusy {
		t.Fatalf("手动会话占用时自动铸造应返回 errManualCaptchaBusy，得到 %v", err)
	}
	if elapsed := time.Since(begin); elapsed > time.Second {
		t.Fatalf("自动铸造不应排队干等，实际耗时 %v", elapsed)
	}
	if mintCalls.Load() != 0 {
		t.Fatalf("手动会话占用时不应调用自动铸造，实际 %d 次", mintCalls.Load())
	}
	lease.Release()
	if _, err := s.mintCaptchaPaced(context.Background()); err != nil {
		t.Fatalf("Release 后自动铸造应恢复: %v", err)
	}
	if mintCalls.Load() != 1 {
		t.Fatalf("Release 后应恰好铸造一次，实际 %d 次", mintCalls.Load())
	}
}

type errFake string

func (e errFake) Error() string { return string(e) }

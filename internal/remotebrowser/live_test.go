package remotebrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/captcha"
)

// TestRemoteBrowserLive 是联网 + 需要本机 Chrome 的手工测试（CI 默认跳过）：
//
//	XHX_REMOTE_LIVE=1 go test ./internal/remotebrowser -run TestRemoteBrowserLive -v -count=1
//
// 用本地页面验证完整闭环：启动无头 Chrome → 注入脚本 → 点击聚焦输入框 →
// 回放 CDP 鼠标拖动滑块 → 回放输入文字 → 轮询到 done → 回调结果 → 会话关闭。
func TestRemoteBrowserLive(t *testing.T) {
	if os.Getenv("XHX_REMOTE_LIVE") != "1" {
		t.Skip("设置 XHX_REMOTE_LIVE=1 才跑（需要本机 Chrome）")
	}
	const page = `<!doctype html><meta charset="utf-8">
<style>body{margin:0;font-family:sans-serif}#track{position:fixed;left:100px;top:100px;width:400px;height:40px;background:#ccc}
#knob{position:absolute;left:0;top:0;width:40px;height:40px;background:#f00}#inp{position:fixed;left:100px;top:200px;width:220px;height:30px}</style>
<input id="inp"><div id="track"><div id="knob"></div></div>
<script>
window.__drag = 0; window.__typed = ''; window.__down = false;
document.getElementById('inp').addEventListener('input', e => { window.__typed = e.target.value; });
const knob = document.getElementById('knob');
knob.addEventListener('mousedown', e => { window.__down = true; e.preventDefault(); });
document.addEventListener('mousemove', e => {
  if (!window.__down) return;
  const left = Math.max(0, Math.min(360, e.clientX - 120));
  knob.style.left = left + 'px';
  window.__drag = left;
});
document.addEventListener('mouseup', () => { window.__down = false; });
</script>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()

	m := NewManager()
	var closed atomic.Bool
	var gotData atomic.Value
	doneCh := make(chan struct{})
	sess, ticket, err := m.Start(Options{
		Key: "live-test", Kind: "test", Title: "live test",
		URL:           srv.URL + "/",
		SetupScript:   `(() => { window.__setup = true; return true; })()`,
		ReadyScript:   `({ready: !!window.__setup, error: ''})`,
		ClickSelector: "#inp",
		PollScript: `(() => {
			const ok = window.__typed === 'ok' && window.__drag >= 350;
			return {done: ok, error: '', data: ok ? {typed: window.__typed, drag: window.__drag} : null};
		})()`,
		OnDone: func(ctx context.Context, data json.RawMessage) (map[string]any, bool) {
			gotData.Store(string(data))
			return map[string]any{"ok": true, "status": "ok", "message": "done"}, false
		},
		OnClose: func() { closed.Store(true); close(doneCh) },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if ticket == "" {
		t.Fatal("缺少 ticket")
	}
	defer m.Stop(sess.id)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 等 live 状态。
	for {
		if info := m.Active(); info != nil && info.State == "live" {
			break
		}
		sess.mu.Lock()
		state, errMsg, finished := sess.state, sess.errMsg, sess.finished
		sess.mu.Unlock()
		if finished {
			t.Fatalf("会话提前结束: state=%s err=%s events=%s", state, errMsg, stringJoin(sess.popEvents()))
		}
		select {
		case <-ctx.Done():
			t.Fatalf("等待会话 live 超时: state=%s err=%s events=%s", state, errMsg, stringJoin(sess.popEvents()))
		case <-time.After(100 * time.Millisecond):
		}
	}
	// 等至少一帧 JPEG（FF D8 开头）。
	var frame []byte
	for frame == nil {
		frame = sess.popFrame()
		select {
		case <-ctx.Done():
			t.Fatal("等待 screencast 帧超时")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if len(frame) < 2 || frame[0] != 0xff || frame[1] != 0xd8 {
		t.Fatalf("帧不像 JPEG: len=%d", len(frame))
	}
	// 输入文字（#inp 已被 ClickSelector 点中聚焦）。
	sess.cmds <- InputCommand{T: "text", Text: "ok"}
	// 拖动滑块：按下 → 多步移动 → 松开。
	sess.cmds <- InputCommand{T: "mouse", Type: "mouseMoved", X: 120, Y: 120}
	sess.cmds <- InputCommand{T: "mouse", Type: "mousePressed", X: 120, Y: 120, Button: "left", Buttons: 1, ClickCount: 1}
	for x := 140.0; x <= 480; x += 20 {
		sess.cmds <- InputCommand{T: "mouse", Type: "mouseMoved", X: x, Y: 120, Button: "none", Buttons: 1}
	}
	sess.cmds <- InputCommand{T: "mouse", Type: "mouseReleased", X: 480, Y: 120, Button: "left", Buttons: 0, ClickCount: 1}

	select {
	case <-doneCh:
	case <-ctx.Done():
		evs := sess.popEvents()
		t.Fatalf("会话未在超时内完成；剩余事件=%s", stringJoin(evs))
	}
	if !closed.Load() {
		t.Fatal("OnClose 未调用")
	}
	data, _ := gotData.Load().(string)
	if !strings.Contains(data, `"typed":"ok"`) || !strings.Contains(data, `"drag":360`) {
		t.Fatalf("OnDone 数据不对: %s", data)
	}
	// 事件队列里应有 result（finish 的 closed 事件可能已被写协程消费不到，这里不强求）。
	foundResult := false
	for _, ev := range sess.popEvents() {
		if strings.Contains(string(ev), `"type":"result"`) {
			foundResult = true
		}
	}
	if !foundResult {
		t.Fatal("事件队列里应包含 result 事件")
	}
	t.Logf("live ok: frame=%d bytes, data=%s", len(frame), data)
}

func stringJoin(evs [][]byte) string {
	var sb strings.Builder
	for _, e := range evs {
		sb.WriteString(string(e))
		sb.WriteByte('\n')
	}
	return fmt.Sprintf("[%s]", sb.String())
}

// TestCaptchaHarnessLive 验证人工过验证 harness 能在真实站点上就绪并弹出滑块
// （需要本机 Chrome + 外网，CI 默认跳过）：
//
//	XHX_CAPTCHA_LIVE=1 go test ./internal/remotebrowser -run TestCaptchaHarnessLive -v -count=1
func TestCaptchaHarnessLive(t *testing.T) {
	if os.Getenv("XHX_CAPTCHA_LIVE") != "1" {
		t.Skip("设置 XHX_CAPTCHA_LIVE=1 才跑（需要本机 Chrome + 外网）")
	}
	m := NewManager()
	doneCh := make(chan struct{})
	var closed atomic.Bool
	sess, _, err := m.Start(Options{
		Key:           "captcha-harness-live",
		Kind:          "daily_claim",
		Title:         "captcha harness live",
		URL:           captcha.DefaultPageURL,
		SetupScript:   captcha.HarnessScript("", "", ""),
		ReadyScript:   captcha.HarnessReadyScript(),
		ClickSelector: captcha.HarnessClickSelector,
		PollScript: `(() => {
			const slider = document.getElementById('aliyunCaptcha-sliding-slider');
			const body = document.getElementById('aliyunCaptcha-sliding-body');
			const ok = !!(slider && body);
			return {done: ok, error: ok ? '' : String(window.__err || ''), data: ok ? {slider: true} : null};
		})()`,
		OnDone: func(ctx context.Context, data json.RawMessage) (map[string]any, bool) {
			return map[string]any{"ok": true, "status": "ok", "message": "slider shown"}, false
		},
		OnClose: func() { closed.Store(true); close(doneCh) },
		Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer m.Stop(sess.id)
	select {
	case <-doneCh:
	case <-time.After(60 * time.Second):
		sess.mu.Lock()
		state, errMsg := sess.state, sess.errMsg
		sess.mu.Unlock()
		t.Fatalf("等滑块弹出超时: state=%s err=%s events=%s", state, errMsg, stringJoin(sess.popEvents()))
	}
	if !closed.Load() {
		t.Fatal("OnClose 未调用")
	}
	found := false
	for _, ev := range sess.popEvents() {
		if strings.Contains(string(ev), `"type":"result"`) && strings.Contains(string(ev), `"ok":true`) {
			found = true
		}
	}
	if !found {
		t.Fatal("未收到 result 事件")
	}
}

// manual.go 每日 300 的「人工过安全验证」闭环。
//
// 自动无头浏览器过滑块遇到风控升级（滑块不弹 / 轨迹不被接受 / 上游判
// captcha_invalid）时，不再硬扛也不直接判死：tryDailyClaim 把账号记进
// manualNeed（面板账号行给「手动验证」按钮），用户点开面板内嵌浏览器，
// 在实时画面里亲手拖一次滑块；验证通过后浏览器侧把 captchaVerifyParam
// 交给本文件 ManualDailyClaim 完成 prepare → submit。
//
// 并发纪律：
//   - 全局只有一个验证码浏览器（mintSlot，容量 1）：手动会话整个生命周期
//     都占着它，自动铸造见 manualBusy 直接跳过本轮，不排队干等；
//   - 同一账号同时只能有一个领取动作（beginClaim）；
//   - 会话关闭时通过 ManualClaimLease.Release 归还闸门，并按最小间隔推迟
//     下一次自动铸造（同一出口短时间连续要票会触发验证码风控）。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/upstream"
)

type manualNeedEntry struct {
	day  string
	note string
}

func todayKeyCST() string {
	return time.Now().In(shanghai()).Format("2006-01-02")
}

// noteManualClaim 记下某账号今天自动领取遇到安全验证、需要人工完成。
func (s *Scheduler) noteManualClaim(uid, note string) {
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	if s.manualNeed == nil {
		s.manualNeed = map[string]manualNeedEntry{}
	}
	s.manualNeed[uid] = manualNeedEntry{day: todayKeyCST(), note: note}
}

// clearManualClaim 清掉待手动标记（领取成功 / 已到账 / 手动完成时）。
func (s *Scheduler) clearManualClaim(uid string) {
	s.autoMu.Lock()
	delete(s.manualNeed, uid)
	s.autoMu.Unlock()
}

// ManualClaimPending 返回今天需要人工过安全验证的账号及原因（uid → note）。
// 供面板 overview 下发，账号行据此显示「需手动 / 手动验证」入口。
func (s *Scheduler) ManualClaimPending() map[string]string {
	today := todayKeyCST()
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	out := map[string]string{}
	for uid, e := range s.manualNeed {
		if e.day == today {
			out[uid] = e.note
		}
	}
	return out
}

// ManualClaimLease 是手动过验证会话占用的资源租约：全局验证码浏览器闸门 +
// 单账号领取锁。由内嵌浏览器会话的 OnClose 回调 Release（幂等）。
type ManualClaimLease struct {
	s    *Scheduler
	a    *auth.Auth
	uid  string
	once sync.Once
}

// UID 返回租约对应的账号 uid。
func (l *ManualClaimLease) UID() string { return l.uid }

// Account 返回租约对应的账号。
func (l *ManualClaimLease) Account() *auth.Auth { return l.a }

// BeginManualClaim 为账号的手动过验证会话占住验证码浏览器闸门与单号领取锁。
func (s *Scheduler) BeginManualClaim(uid string) (*ManualClaimLease, error) {
	a := s.pool.AuthByUID(uid)
	if a == nil {
		return nil, fmt.Errorf("账号 %s 不存在", uid)
	}
	if !s.beginClaim(uid) {
		return nil, errors.New("该账号已有领取任务在进行中，请稍后再试")
	}
	select {
	case s.mintSlot <- struct{}{}:
	default:
		s.endClaim(uid)
		return nil, errors.New("验证码浏览器正忙（自动领取或另一个手动会话进行中），请稍后再试")
	}
	s.manualBusy.Store(true)
	return &ManualClaimLease{s: s, a: a, uid: uid}, nil
}

// Release 归还闸门与单号锁；按最小间隔推迟下一次自动铸造。
func (l *ManualClaimLease) Release() {
	if l == nil || l.s == nil {
		return
	}
	l.once.Do(func() {
		l.s.lastMint = time.Now()
		l.s.manualBusy.Store(false)
		<-l.s.mintSlot
		l.s.endClaim(l.uid)
	})
}

// ManualDailyClaim 用人工过验证拿到的 captchaVerifyParam 完成一次每日 300 领取。
//
// 返回的 retry=true 表示票据/领取令牌被上游拒（captcha_invalid /
// claim_token_invalid），调用方应重新加载验证页让用户再拖一次；
// retry=false 且 Status=ok 表示已到账并更新了账号/池状态。
func (s *Scheduler) ManualDailyClaim(ctx context.Context, lease *ManualClaimLease, captchaParam string) (out CheckinOutcome, retry bool) {
	if lease == nil || lease.a == nil {
		return CheckinOutcome{Status: "failed", Message: "手动领取会话无效"}, false
	}
	a := lease.a
	out = CheckinOutcome{UID: lease.uid, Nickname: a.Snapshot().Nickname}
	param := strings.TrimSpace(captchaParam)
	if param == "" {
		out.Status = "failed"
		out.Message = "没有拿到验证码票据，请重新拖动滑块"
		return out, true
	}
	token, points, err := s.up.DailyClaimPrepare(ctx, a)
	if err != nil {
		out.Status = "failed"
		out.Message = "申请领取失败：" + err.Error()
		return out, false
	}
	status, err := s.up.DailyClaimSubmit(ctx, a, token, param)
	if err != nil {
		if upstream.IsRetryableDailyClaimError(err) {
			out.Status = "failed"
			out.Message = "验证码票据未被上游接受，请重新拖动滑块再试一次（" + err.Error() + "）"
			return out, true
		}
		out.Status = "failed"
		out.Message = "每日积分领取失败：" + err.Error()
		return out, false
	}
	if status != "claimed" && status != "success" && status != "ok" {
		out.Status = "failed"
		out.Message = fmt.Sprintf("领取返回未知状态 %q", status)
		return out, false
	}
	a.MarkCheckedIn()
	_ = a.SaveAtomic()
	if points <= 0 {
		points = 300
	}
	s.autoMu.Lock()
	if s.dailyProgress == nil {
		s.dailyProgress = map[string]*dailyClaimProgress{}
	}
	s.dailyProgress[lease.uid] = &dailyClaimProgress{day: todayKeyCST(), done: true}
	delete(s.manualNeed, lease.uid)
	s.autoMu.Unlock()
	s.pool.NoteCheckedIn(lease.uid, time.Now())
	out.Status = "ok"
	out.Message = fmt.Sprintf("每日积分领取成功（+%d 分）", points)
	out.Credits = s.refreshCredits(ctx, a)
	return out, false
}

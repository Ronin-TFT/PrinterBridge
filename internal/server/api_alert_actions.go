package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 处理正在告警的问题：确认（不再提醒）、暂停提醒一段时间，以及撤销。
//
// 请求必须带上页面显示的告警编号（episode_id）：告警在此期间已恢复或重新触发时返回 409，
// 避免把旧告警的处理套到新告警上。同一告警的多次操作以最后一次为准；重复同样的操作没有副作用。
// 操作成功后，尚未发出的提醒会被取消；但正在发送中的那一条可能仍会送达。
// 告警结束（恢复、规则停用或删除、打印机移除）时，确认和暂停自动清除。

const (
	maxAckNote     = 200
	minSnooze      = time.Hour
	maxSnooze      = 30 * 24 * time.Hour
	snoozeDeadband = time.Minute // until 允许比 now+1h 略早，抵消页面和服务器的时间差
)

type alertActionReq struct {
	Key       string   `json:"key"`
	EpisodeID string   `json:"episode_id"`
	Note      string   `json:"note"`     // ack
	Duration  Duration `json:"duration"` // snooze：与 until 二选一
	Until     string   `json:"until"`    // snooze：RFC 3339
}

var errAlertChanged = &apiError{Status: 409, Code: "conflict", Message: "这条告警已恢复或重新触发，请刷新页面后再操作"}

// alertAction 在一个事务中检查告警、修改状态、取消提醒并写审计记录。
func (a *App) alertAction(r *http.Request, action string, apply func(st *AlertState, req alertActionReq, actor string, now time.Time) (string, error)) (AlertState, error) {
	var req alertActionReq
	if err := decode(r, &req); err != nil {
		return AlertState{}, err
	}
	if req.Key == "" || req.EpisodeID == "" {
		return AlertState{}, badRequest("key", "缺少告警编号")
	}
	actor := actorOf(who(r))
	var out AlertState
	err := a.st.Update(func(tx *bolt.Tx) error {
		var st AlertState
		if err := getJSON(tx, bAlerts, req.Key, &st); err != nil {
			if errors.Is(err, ErrNotFound) {
				return errAlertChanged
			}
			return err
		}
		if st.State != AlertFiring || st.EpisodeID != req.EpisodeID {
			return errAlertChanged
		}
		now := a.now()
		detail, err := apply(&st, req, actor, now)
		if err != nil {
			return err
		}
		if st.remindersMuted(now) {
			if err := cancelReminders(tx, st.EpisodeID, "告警已确认或暂停，不再提醒"); err != nil {
				return err
			}
		}
		if err := addAudit(tx, now, actor, "alert."+action, st.Key, detail); err != nil {
			return err
		}
		out = st
		return putJSON(tx, bAlerts, st.Key, st)
	})
	return out, err
}

func (a *App) hAckAlert(w http.ResponseWriter, r *http.Request) error {
	st, err := a.alertAction(r, "ack", func(st *AlertState, req alertActionReq, actor string, now time.Time) (string, error) {
		note := strings.TrimSpace(req.Note)
		if err := checkText("note", note, maxAckNote); err != nil {
			return "", err
		}
		if strings.ContainsFunc(note, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
			return "", badRequest("note", "备注不能包含控制字符")
		}
		if st.AckedAt.IsZero() {
			st.AckedAt = now
		}
		st.AckedBy, st.AckNote = actor, note
		return "确认告警" + noteDetail(note), nil
	})
	return writeAlertResult(w, st, err)
}

func (a *App) hUnackAlert(w http.ResponseWriter, r *http.Request) error {
	st, err := a.alertAction(r, "unack", func(st *AlertState, _ alertActionReq, _ string, _ time.Time) (string, error) {
		// 只撤销确认，不改变暂停；已取消的提醒不会恢复，之后按提醒间隔继续
		st.AckedAt, st.AckedBy, st.AckNote = time.Time{}, "", ""
		return "撤销确认", nil
	})
	return writeAlertResult(w, st, err)
}

func (a *App) hSnoozeAlert(w http.ResponseWriter, r *http.Request) error {
	st, err := a.alertAction(r, "snooze", func(st *AlertState, req alertActionReq, actor string, now time.Time) (string, error) {
		var until time.Time
		switch {
		case req.Duration != 0 && req.Until != "":
			return "", badRequest("duration", "暂停时长和截止时间只能填一个")
		case req.Duration != 0:
			if req.Duration.D() < minSnooze || req.Duration.D() > maxSnooze {
				return "", badRequest("duration", "暂停时长应在 1 小时到 30 天之间")
			}
			until = now.Add(req.Duration.D())
		case req.Until != "":
			t, err := time.Parse(time.RFC3339, req.Until)
			if err != nil {
				return "", badRequest("until", "截止时间格式不正确")
			}
			if d := t.Sub(now); d < minSnooze-snoozeDeadband || d > maxSnooze {
				return "", badRequest("until", "截止时间应在 1 小时到 30 天之后")
			}
			until = t
		default:
			return "", badRequest("duration", "请选择暂停多久")
		}
		st.SnoozeUntil, st.SnoozedBy = until.UTC().Truncate(time.Second), actor
		return "暂停提醒到 " + until.Format(time.RFC3339), nil
	})
	return writeAlertResult(w, st, err)
}

func (a *App) hUnsnoozeAlert(w http.ResponseWriter, r *http.Request) error {
	st, err := a.alertAction(r, "unsnooze", func(st *AlertState, _ alertActionReq, _ string, _ time.Time) (string, error) {
		st.SnoozeUntil, st.SnoozedBy = time.Time{}, ""
		return "取消暂停", nil
	})
	return writeAlertResult(w, st, err)
}

func noteDetail(note string) string {
	if note == "" {
		return ""
	}
	return fmt.Sprintf("：%s", note)
}

func writeAlertResult(w http.ResponseWriter, st AlertState, err error) error {
	if err != nil {
		return err
	}
	writeData(w, 200, st)
	return nil
}

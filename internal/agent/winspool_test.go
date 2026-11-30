package agent

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
)

func TestWinQueue(t *testing.T) {
	q, ok := winQueue(WinPrinter{Name: "HP LaserJet", Driver: "HP Universal", Port: "USB001", Status: psOffline | psTonerLow})
	if !ok || q.Status != agentproto.StatusOffline || len(q.Reasons) != 2 {
		t.Fatalf("%+v", q)
	}
	if _, ok := winQueue(WinPrinter{Name: "Microsoft Print to PDF", Port: "PORTPROMPT:"}); ok {
		t.Fatal("虚拟打印机应跳过")
	}
	q, _ = winQueue(WinPrinter{Name: "P", Port: "USB002", Status: psPrinting})
	if q.Status != agentproto.StatusPrinting {
		t.Fatalf("%+v", q)
	}
}

// 辅助子进程卡住时按超时结束。
func TestWinspoolHelperTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("使用 sleep 命令")
	}
	w := &Winspool{Exe: "/bin/sleep", Args: []string{"5"}, Timeout: 200 * time.Millisecond}
	start := time.Now()
	if _, _, err := w.Collect(context.Background()); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("应超时结束：%v %v", err, time.Since(start))
	}
	w = &Winspool{Exe: "/bin/echo", Args: []string{`[{"name":"P","port":"USB001","status":0,"attributes":64}]`}}
	qs, complete, err := w.Collect(context.Background())
	if err != nil || !complete || len(qs) != 1 || qs[0].Status != agentproto.StatusIdle {
		t.Fatalf("%+v %v %v", qs, complete, err)
	}
}

// 队列标识：过长或含控制字符的名称用完整名称的哈希，不同名称不会共用标识。
func TestQueueKey(t *testing.T) {
	if k, ok := queueKey("HP_USB"); !ok || k != "HP_USB" {
		t.Fatal(k)
	}
	if _, ok := queueKey(""); ok {
		t.Fatal("空名称")
	}
	long := strings.Repeat("p", 200)
	k1, _ := queueKey(long + "1")
	k2, _ := queueKey(long + "2")
	if k1 == k2 || !agentproto.ValidKey(k1) || !strings.HasPrefix(k1, hashKeyPrefix) {
		t.Fatalf("长名称：%s %s", k1, k2)
	}
	if k, _ := queueKey("a\x01b"); !strings.HasPrefix(k, hashKeyPrefix) {
		t.Fatal("控制字符")
	}
	if k, _ := queueKey(k1); k == k1 {
		t.Fatal("看起来像哈希标识的名称也应哈希，避免与哈希标识相同")
	}
	q1, _ := winQueue(WinPrinter{Name: long + "1", Port: "USB001"})
	q2, _ := winQueue(WinPrinter{Name: long + "2", Port: "USB001"})
	if q1.Key == q2.Key {
		t.Fatal("Windows 长名称不应合并")
	}
}

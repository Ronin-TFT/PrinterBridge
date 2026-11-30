package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
)

// WinPrinter 是 EnumPrintersW（级别 2）返回的一台本机打印机（只取需要的字段）。
type WinPrinter struct {
	Name       string `json:"name"`
	Driver     string `json:"driver,omitempty"`
	Port       string `json:"port,omitempty"`
	Status     uint32 `json:"status"`
	Attributes uint32 `json:"attributes"`
}

// PRINTER_STATUS_*（winspool.h）
const (
	psPaused           = 0x00000001
	psError            = 0x00000002
	psPaperJam         = 0x00000008
	psPaperOut         = 0x00000010
	psPaperProblem     = 0x00000040
	psOffline          = 0x00000080
	psPrinting         = 0x00000400
	psOutputBinFull    = 0x00000800
	psNotAvailable     = 0x00001000
	psProcessing       = 0x00004000
	psTonerLow         = 0x00020000
	psNoToner          = 0x00040000
	psUserIntervention = 0x00100000
	psDoorOpen         = 0x00400000
)

// 不是实体打印机的端口（虚拟打印机）
var virtualPorts = []string{"portprompt:", "nul:", "shrfax:", "file:", "xpsport:", "onenote", "microsoft.office", "pdf"}

// winQueue 把 winspool 的打印机转换成上报的队列。状态来自打印后台程序，USB 打印机断开时
// 不一定能及时反映；没有耗材余量（Bidi 读取是以后的实验性选项）。
func winQueue(p WinPrinter) (agentproto.Queue, bool) {
	key, ok := queueKey(p.Name)
	if !ok {
		return agentproto.Queue{}, false
	}
	port := strings.ToLower(p.Port)
	for _, v := range virtualPorts {
		if strings.HasPrefix(port, v) {
			return agentproto.Queue{}, false
		}
	}
	q := agentproto.Queue{Key: key, DisplayName: clip(p.Name, 256), Driver: clip(p.Driver, 256), Status: agentproto.StatusIdle}
	add := func(bit uint32, reason string) {
		if p.Status&bit != 0 {
			q.Reasons = append(q.Reasons, reason)
		}
	}
	add(psPaused, "paused")
	add(psPaperJam, "media-jam")
	add(psPaperOut, "media-empty")
	add(psPaperProblem, "media-needed")
	add(psOffline, "offline-report")
	add(psNotAvailable, "offline-report")
	add(psOutputBinFull, "output-area-full")
	add(psTonerLow, "toner-low")
	add(psNoToner, "toner-empty")
	add(psUserIntervention, "user-intervention-required")
	add(psDoorOpen, "door-open")
	switch {
	case p.Status&(psOffline|psNotAvailable) != 0:
		q.Status = agentproto.StatusOffline
	case p.Status&(psPaused|psError) != 0:
		q.Status = agentproto.StatusStopped
	case p.Status&(psPrinting|psProcessing) != 0:
		q.Status = agentproto.StatusPrinting
	}
	return q, true
}

// queueKey 返回队列的标识：名称本身能作为标识时直接使用；过长或含控制字符时用完整名称的
// SHA-256（不截断，避免不同的队列共用一个标识）。
func queueKey(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	if agentproto.ValidKey(name) && !strings.HasPrefix(name, hashKeyPrefix) {
		return name, true
	}
	sum := sha256.Sum256([]byte(name))
	return hashKeyPrefix + hex.EncodeToString(sum[:]), true
}

const hashKeyPrefix = "sha256:"

// Winspool 通过辅助子进程读取 Windows 本机打印机：驱动调用可能卡住，放在可以被杀掉的子进程里，超时即结束。
type Winspool struct {
	// Exe 和 Args 是辅助子进程的命令（默认是本程序的 agent winspool-helper）
	Exe     string
	Args    []string
	Timeout time.Duration
}

// Collect 运行辅助子进程并解析输出。
func (w *Winspool) Collect(ctx context.Context) ([]agentproto.Queue, bool, error) {
	exe, args := w.Exe, w.Args
	if exe == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, false, err
		}
		exe, args = self, []string{"agent", "winspool-helper"}
	}
	timeout := w.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	var out, errb limitedBuffer
	out.max, errb.max = 4<<20, 4<<10
	cmd.Stdout, cmd.Stderr = &out, &errb
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, false, errors.New("读取本机打印机超时（打印驱动没有响应），已结束辅助进程")
		}
		return nil, false, fmt.Errorf("读取本机打印机失败：%v %s", err, strings.TrimSpace(errb.String()))
	}
	if out.over {
		return nil, false, errors.New("辅助进程输出过大")
	}
	var ps []WinPrinter
	if err := json.Unmarshal(out.Bytes(), &ps); err != nil {
		return nil, false, fmt.Errorf("无法解析辅助进程输出：%w", err)
	}
	var qs []agentproto.Queue
	seen := map[string]bool{}
	for _, p := range ps {
		if len(qs) >= agentproto.MaxQueues {
			return qs, false, nil
		}
		if q, ok := winQueue(p); ok && !seen[q.Key] {
			seen[q.Key] = true
			qs = append(qs, q)
		}
	}
	return qs, true, nil
}

// limitedBuffer 最多保存 max 字节，超出部分丢弃并记录。
type limitedBuffer struct {
	bytes.Buffer
	max  int
	over bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); len(p) > room {
		b.over = true
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

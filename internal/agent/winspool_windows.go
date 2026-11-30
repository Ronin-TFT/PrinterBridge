//go:build windows

package agent

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procEnumPrinters = windows.NewLazySystemDLL("winspool.drv").NewProc("EnumPrintersW")

const printerEnumLocal = 0x00000002

// printerInfo2 对应 PRINTER_INFO_2W。
type printerInfo2 struct {
	ServerName         *uint16
	PrinterName        *uint16
	ShareName          *uint16
	PortName           *uint16
	DriverName         *uint16
	Comment            *uint16
	Location           *uint16
	DevMode            uintptr
	SepFile            *uint16
	PrintProcessor     *uint16
	Datatype           *uint16
	Parameters         *uint16
	SecurityDescriptor uintptr
	Attributes         uint32
	Priority           uint32
	DefaultPriority    uint32
	StartTime          uint32
	UntilTime          uint32
	Status             uint32
	Jobs               uint32
	AveragePPM         uint32
}

// EnumLocalPrinters 调用 EnumPrintersW(PRINTER_ENUM_LOCAL, 级别 2)，只在辅助子进程中使用。
func EnumLocalPrinters() ([]WinPrinter, error) {
	var needed, returned uint32
	r, _, err := procEnumPrinters.Call(printerEnumLocal, 0, 2, 0, 0,
		uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&returned)))
	if r != 0 {
		// 调用成功且不需要缓冲区：本机没有打印机
		return []WinPrinter{}, nil
	}
	if !errors.Is(err, syscall.ERROR_INSUFFICIENT_BUFFER) || needed == 0 {
		// 其他失败（例如打印后台程序没有运行）不能当作空清单
		return nil, fmt.Errorf("EnumPrintersW: %w", err)
	}
	if needed > 64<<20 {
		return nil, errors.New("打印机列表过大")
	}
	buf := make([]uint64, (needed+7)/8) // 按 8 字节对齐
	r, _, err = procEnumPrinters.Call(printerEnumLocal, 0, 2, uintptr(unsafe.Pointer(&buf[0])), uintptr(needed),
		uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&returned)))
	if r == 0 {
		return nil, err
	}
	infos := unsafe.Slice((*printerInfo2)(unsafe.Pointer(&buf[0])), returned)
	out := make([]WinPrinter, 0, returned)
	for _, in := range infos {
		out = append(out, WinPrinter{
			Name: windows.UTF16PtrToString(in.PrinterName), Driver: windows.UTF16PtrToString(in.DriverName),
			Port: windows.UTF16PtrToString(in.PortName), Status: in.Status, Attributes: in.Attributes,
		})
	}
	return out, nil
}

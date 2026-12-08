package ipp

import (
	"bytes"
	"errors"
	"testing"
)

// 很小的恶意响应不能放大成大量内存分配。
func TestDecodeLimits(t *testing.T) {
	head := []byte{2, 0, 0, 0, 0, 0, 0, 1}
	// 大量连续的打印机组分隔标记：空组复用，不报错也不增长
	b := append([]byte{}, head...)
	b = append(b, bytes.Repeat([]byte{TagPrinter}, 100000)...)
	b = append(b, TagEnd)
	resp, err := Decode(bytes.NewReader(b))
	if err != nil || len(resp.Printers) > 1 {
		t.Fatalf("empty groups: err=%v groups=%d", err, len(resp.Printers))
	}
	// 大量空名称的值：超过上限时报 ErrLimit
	b = append(append([]byte{}, head...), TagPrinter, TagInteger, 0, 1, 'x', 0, 4, 0, 0, 0, 1)
	for i := 0; i < maxValuesPerAttr+1; i++ {
		b = append(b, TagInteger, 0, 0, 0, 4, 0, 0, 0, 1)
	}
	b = append(b, TagEnd)
	if _, err := Decode(bytes.NewReader(b)); !errors.Is(err, ErrLimit) {
		t.Fatalf("values: err=%v", err)
	}
}

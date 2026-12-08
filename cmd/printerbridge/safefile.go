package main

import (
	"errors"
	"fmt"
	"os"
)

// createOutput 创建或覆盖导出文件，权限 0600（未脱敏的导出也可能含设备标识）。
// 已存在的路径必须是普通文件：不跟随符号链接，避免在别人可写的目录里被预先放置的链接
// 引导去截断其他文件。
func createOutput(path string) (*os.File, error) {
	fi, err := os.Lstat(path)
	if err == nil && !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 已存在且不是普通文件（可能是符号链接），请换一个输出路径", path)
	}
	created := errors.Is(err, os.ErrNotExist)
	// 先不截断地打开，通过打开的文件检查（不受打开前后被替换的影响），确认安全后再截断
	// 打开时不跟随链接（Unix O_NOFOLLOW；Windows FILE_FLAG_OPEN_REPARSE_POINT），之后的检查都针对这个句柄
	f, err := openOutput(path)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*os.File, error) {
		f.Close()
		if created {
			os.Remove(path) // 不留下本次新建的空文件
		}
		return nil, err
	}
	if fi, err := f.Stat(); err != nil {
		return fail(err)
	} else if !fi.Mode().IsRegular() {
		return fail(fmt.Errorf("%s 不是普通文件，请换一个输出路径", path))
	}
	// 硬链接同样会让覆盖写到别的文件上
	if unsafe, err := unsafeHandle(f); err != nil {
		return fail(err)
	} else if unsafe {
		return fail(fmt.Errorf("%s 已存在且有多个硬链接或是链接，请换一个输出路径", path))
	}
	// 覆盖已有文件时收紧原来的权限；不是自己的文件（无法改权限）时拒绝，避免写进别人可读的文件
	if err := f.Chmod(0o600); err != nil {
		return fail(fmt.Errorf("无法修改 %s 的权限（可能属于其他用户），请换一个输出路径：%w", path, err))
	}
	if err := restrictOutput(f); err != nil {
		return fail(fmt.Errorf("无法限制 %s 的访问权限：%w", path, err))
	}
	if err := f.Truncate(0); err != nil {
		return fail(err)
	}
	return f, nil
}

// writeOutput 用 createOutput 写入整个文件。
func writeOutput(path string, b []byte) error {
	f, err := createOutput(path)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

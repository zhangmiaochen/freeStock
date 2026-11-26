//go:build !windows

package cne

import "errors"

// 包装脚本（cne-daily.cmd）只存在于 Windows 的计划任务方案里；
// Linux/NAS 走进程内调度器，不需要它。

// InspectWrapper 在非 Windows 上不可用。
func InspectWrapper(path string) (WrapperInfo, error) {
	return WrapperInfo{Path: path}, errors.New("包装脚本只在 Windows 上使用（Linux/NAS 走进程内调度器）")
}

// RepairWrapper 在非 Windows 上不可用。
func RepairWrapper(path string) (WrapperInfo, error) {
	return WrapperInfo{Path: path}, errors.New("包装脚本只在 Windows 上使用（Linux/NAS 走进程内调度器）")
}

// FindWrapper 在非 Windows 上恒返回空。
func FindWrapper(dir string) string { return "" }

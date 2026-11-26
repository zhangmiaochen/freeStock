//go:build windows

package cne

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// InspectWrapper 检查包装脚本调用的 cne 是否存在。
//
// 为什么要检查：实测本机的 `cne-daily.cmd` 里写的是
//
//	set "CNE=cne"
//	where cne >nul 2>nul || set "CNE=D:\...\Scripts\cne.EXE"
//
// 而 pip 装出来的命令叫 **cnequity**，两个都不存在 → 任务 17:30 确实启动，
// 但立刻以 9009（命令未找到）退出。界面只显示"就绪、下次 17:30"，看不出来。
func InspectWrapper(path string) (WrapperInfo, error) {
	info := WrapperInfo{Path: path}
	raw, err := os.ReadFile(path)
	if err != nil {
		return info, fmt.Errorf("读取包装脚本失败：%w", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		if !strings.HasPrefix(lower, "set \"cne=") {
			continue
		}
		value := trimmed[len("set \"cne="):]
		value = strings.TrimSuffix(value, "\"")
		info.CneCommand = strings.TrimSpace(value)
		break
	}
	if info.CneCommand == "" {
		return info, fmt.Errorf("脚本里没有 set \"CNE=…\" 这一行，可能不是本项目的包装脚本")
	}
	// 判定"脚本自己能不能跑起来"：bare 名字按 PATH（**不做 cne→cnequity 的别名回退**），
	// 绝对路径看文件在不在。这里不能用 ResolveCNE —— 它会别名回退，
	// 反而把"脚本里写 cne、PATH 上没有"这种坏案例判成好的。
	info.Broken = !scriptCneUsable(info.CneCommand)
	if resolved, err := ResolveCNE(""); err == nil {
		info.CnePath = resolved
	}
	return info, nil
}

// RepairWrapper 把包装脚本里的 cne 命令换成**解析出来的绝对路径**。
//
// ⚠ **绝不原地截断再写**：实测 `os.WriteFile(path, …)` 在这个文件上
// "open 成功 → write 报 Access is denied"，结果把用户的脚本截成了 0 字节
// （幸好先存了 .bak）。所以这里改成"写临时文件 → 原子替换 → 读回校验"，
// 任何一步失败都保留原文件。
func RepairWrapper(path string) (WrapperInfo, error) {
	resolved, err := ResolveCNE("")
	if err != nil {
		return WrapperInfo{Path: path}, fmt.Errorf("找不到可用的 cne，无法修复包装脚本：%w", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return WrapperInfo{Path: path}, fmt.Errorf("读取包装脚本失败：%w", err)
	}
	lines := strings.Split(string(raw), "\n")
	replaced := false
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		// ⚠ 也要吃掉 `where cne >nul 2>nul || set "CNE=…"` 这种兜底行：
		// 它排在后面、会在 cne 不在 PATH 时**把好值覆盖回不存在的路径**。
		if strings.Contains(strings.ToLower(trimmed), "set \"cne=") {
			if !replaced {
				out = append(out, "set \"CNE="+resolved+"\"")
				replaced = true
			}
			continue // 后面的兜底行一并去掉，避免又指回不存在的路径
		}
		out = append(out, line)
	}
	if !replaced {
		return WrapperInfo{Path: path}, fmt.Errorf("脚本里没有 set \"CNE=…\" 这一行，未改动")
	}
	content := strings.Join(out, "\n")

	backup := fmt.Sprintf("%s.bak-%s", path, time.Now().Format("20060102-150405"))
	if err := os.WriteFile(backup, raw, 0o644); err != nil {
		return WrapperInfo{Path: path}, fmt.Errorf("备份包装脚本失败：%w", err)
	}

	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		removeQuiet(tmp)
		return WrapperInfo{Path: path}, fmt.Errorf("写入临时文件失败（原文件未改动）：%w", err)
	}
	// 替换：先把原文件挪开，再换上新文件；失败就把它挪回来。
	old := path + ".old"
	removeQuiet(old)
	if err := os.Rename(path, old); err != nil {
		removeQuiet(tmp)
		return WrapperInfo{Path: path}, fmt.Errorf("替换包装脚本失败（原文件未改动）：%w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Rename(old, path) // 回滚
		removeQuiet(tmp)
		return WrapperInfo{Path: path}, fmt.Errorf("替换包装脚本失败（已回滚）：%w", err)
	}
	removeQuiet(old)

	// 读回校验：确认真的写进去了、且 cne 路径正确
	check, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(check), "set \"CNE="+resolved+"\"") {
		_ = os.WriteFile(path, raw, 0o644) // 尽力还原
		return WrapperInfo{Path: path}, fmt.Errorf("写入后校验失败，已尝试还原原文件")
	}
	return WrapperInfo{Path: path, CneCommand: resolved, CnePath: resolved}, nil
}

func removeQuiet(path string) { _ = os.Remove(path) }

// FindWrapper 在给定目录里找包装脚本（cne-daily.cmd / cne-daily.bat）。
func FindWrapper(dir string) string {
	for _, name := range []string{"cne-daily.cmd", "cne-daily.bat", "CNE-daily.cmd"} {
		candidate := filepath.Join(dir, name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// scriptCneUsable 判断脚本里写的那个命令**按脚本自己的方式**能不能启动。
func scriptCneUsable(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	if strings.ContainsAny(cmd, `/\`) {
		if _, err := os.Stat(cmd); err != nil {
			return false
		}
		return true
	}
	_, err := exec.LookPath(cmd)
	return err == nil
}

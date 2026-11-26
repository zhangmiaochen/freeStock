//go:build windows

package cne

import (
	"fmt"
	"os"
	"strings"
)

// taskSecurityScript 读一个计划任务的 SDDL 与当前用户 SID。
//
// 用途只有一个：在"改任务被拒绝访问"时，把**根因**说清楚。
// 实测本机：任务所有者是 BUILTIN\Administrators，普通权限账户在 DACL 里
// 只有 `FR`（FILE_GENERIC_READ）—— 于是 query 成功、enable/disable/change
// 全部 `ERROR: Access is denied.`，而界面只看到一句"拒绝访问"，无从下手。
const taskSecurityScript = `
$ErrorActionPreference = 'Stop'
$svc = New-Object -ComObject Schedule.Service
$svc.Connect()
$task = $svc.GetFolder('\').GetTask($env:FREESTOCK_TASK_NAME)
Write-Output ("SDDL=" + $task.GetSecurityDescriptor(7))
Write-Output ("SID=" + [Security.Principal.WindowsIdentity]::GetCurrent().User.Value)
`

// taskSecurity 是任务 SDDL + 当前用户 SID。
type taskSecurity struct {
	SDDL string
	SID  string
}

func readTaskSecurity(name string) (taskSecurity, error) {
	cmd := hiddenCommand("powershell", "-NoProfile", "-NonInteractive", "-Command", taskSecurityScript)
	cmd.Env = append(buildTaskEnv(), "FREESTOCK_TASK_NAME="+name)
	out, err := cmd.CombinedOutput()
	if err != nil {
		plain := hiddenCommand("powershell", "-NoProfile", "-NonInteractive", "-Command", taskSecurityScript)
		plain.Env = append(os.Environ(), "FREESTOCK_TASK_NAME="+name)
		if out2, err2 := plain.CombinedOutput(); err2 == nil {
			out = out2
		} else {
			return taskSecurity{}, fmt.Errorf("读取任务安全描述符失败：%v（%s）", err, strings.TrimSpace(decodeConsole(out)))
		}
	}
	text := decodeConsole(out)
	sec := taskSecurity{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "SDDL="); ok {
			sec.SDDL = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "SID="); ok {
			sec.SID = strings.TrimSpace(v)
		}
	}
	if sec.SDDL == "" {
		return sec, fmt.Errorf("没读到任务的 SDDL（%s）", strings.TrimSpace(text))
	}
	return sec, nil
}

// userCanWriteTask 判断 DACL 里当前用户是否被授予写权限。
//
// 只认**显式 ACE**（当前 SID 的那一条）：
//   - `FA` / `GA` / `0x…`（掩码里带写位）→ 可写
//   - `FR` / `GR` / `R` / `GX` → 只读
//
// 组授权（Administrators 等）不在这里判断 —— 我们只关心"当前令牌行不行"，
// 而当前令牌是不是管理员由调用方另行判断。
func userCanWriteTask(sddl, sid string) bool {
	if sddl == "" || sid == "" {
		return false
	}
	idx := strings.Index(sddl, "D:")
	if idx < 0 {
		return false
	}
	dacl := sddl[idx+2:]
	for _, ace := range strings.Split(dacl, ")") {
		ace = strings.TrimPrefix(ace, "(")
		if ace == "" {
			continue
		}
		parts := strings.Split(ace, ";")
		if len(parts) < 6 {
			continue
		}
		rights := parts[2]
		trustee := parts[5]
		if !strings.EqualFold(trustee, sid) {
			continue
		}
		if rights == "" {
			continue
		}
		upper := strings.ToUpper(rights)
		// FA = FULL, GA = GENERIC_ALL, 0x… 里包含写位
		if upper == "FA" || upper == "GA" || upper == "0X1F01FF" || upper == "0X1F019F" {
			return true
		}
		if strings.HasPrefix(upper, "0X") {
			if mask, ok := parseHexMask(upper); ok && mask&0xF0000 != 0 {
				return true
			}
			// 任务专用掩码 0x1f019f 含写；0x1f019f 见上面的显式判断
			if mask, ok := parseHexMask(upper); ok && mask&0x00000002 != 0 {
				return true
			}
			continue
		}
		// 标准权限缩写：只要不是纯读，就当作含写
		if strings.Contains(upper, "FR") || upper == "GR" || upper == "R" || upper == "GX" {
			return false
		}
		if strings.Contains(upper, "W") || strings.Contains(upper, "G") {
			return true
		}
	}
	return false
}

func parseHexMask(s string) (uint32, bool) {
	s = strings.TrimPrefix(strings.ToLower(s), "0x")
	var mask uint32
	if _, err := fmt.Sscanf(s, "%x", &mask); err != nil {
		return 0, false
	}
	return mask, true
}

// writeDeniedHint 生成"为什么改不了、怎么改"的完整提示。
func writeDeniedHint(taskName string) string {
	sec, err := readTaskSecurity(taskName)
	if err != nil {
		return "\n  提示：这个任务可能不是由当前账户创建的；" +
			"请以管理员身份运行本程序一次再操作。"
	}
	owner := "未知"
	if idx := strings.Index(sec.SDDL, "O:"); idx == 0 {
		rest := sec.SDDL[2:]
		if end := strings.Index(rest, "G:"); end > 0 {
			owner = rest[:end]
		}
	}
	if userCanWriteTask(sec.SDDL, sec.SID) {
		return "\n  提示：当前账户对任务有写权限，失败原因可能是任务正在运行或计划服务拒绝，请在任务计划程序里删除后重建。"
	}
	return fmt.Sprintf(`
  原因：任务 %s 是**管理员**创建的（所有者 %s），当前普通权限只在 DACL 里拿到 `+"`FR`（只读）"+`，
  所以查询能看到、开启/关闭/改时间/删除全部「拒绝访问」。
  两种修法（任选其一）：
    A. 右键本程序 →「以管理员身份运行」，再点一次开关（管理员可改这两个任务）；
    B. 以管理员身份打开 PowerShell，粘贴下面一行，把修改权限授予当前账户：
       $s=New-Object -ComObject Schedule.Service; $s.Connect(); $f=$s.GetFolder('\'); foreach($n in '%s','%s'){ $t=$f.GetTask($n); $d=$t.GetSecurityDescriptor(7); $i=$d.IndexOf('D:'); $sid=[Security.Principal.WindowsIdentity]::GetCurrent().User.Value; $t.SetSecurityDescriptor($d.Substring(0,$i)+'D:(A;ID;FA;;;'+$sid+')'+$d.Substring($i+2),7) }
  改完之后回到这里点「刷新」，开关就能用了。`, taskName, owner, TaskDaily, TaskStale)
}

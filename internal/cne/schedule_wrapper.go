package cne

// WrapperInfo 是包装脚本的检查结果。
type WrapperInfo struct {
	Path string `json:"path"`
	// CneCommand 是脚本里当前用来跑的 cne 命令（第一行 set "CNE=…"）
	CneCommand string `json:"cneCommand"`
	// CnePath 是把 CneCommand 解析成可执行文件后的路径（解析不到为空）
	CnePath string `json:"cnePath"`
	// Broken 表示脚本调用的 cne 找不到 —— 任务会以 9009 退出，等于没跑
	Broken bool `json:"broken"`
}

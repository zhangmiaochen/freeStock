// Package cnlake 只读访问 cnequity 数据湖的 parquet。
//
// 数据湖有两代布局，读取侧都要支持：
//
//   - 0.24 及更早：`curated/<数据集>/<分区>/part-merged.parquet`；
//   - 0.25 起：`lake/data/main/<数据集>/<分区>/*.parquet`（湖目录）。
//
// 两者都按分区目录存放 parquet，区别只在根目录和分区名（0.25 的分区值
// 不再带 `trade_date=` 前缀）。读取时按"根目录存在哪个就用哪个"选择。
package cnlake

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"
)

// 常见的数据湖位置，Open 时按顺序探测。
var defaultRoots = []string{
	`D:\workspace\stockTool\CNEquity\data\cnequity`,
	`C:\workspace\stockTool\CNEquity\data\cnequity`,
}

// 财务相关数据集，按重要性排序。
var financeDatasets = []string{
	"financial_statement_items",
	"earnings_disclosure_schedule",
	"valuation_metrics",
	"share_structure",
	"shareholder_counts",
	"top_holders",
}

// Lake 是数据湖的只读句柄。
type Lake struct {
	root string
	// base 是数据集根目录：旧版 `<root>/curated`，0.25 版 `<root>/lake/data/main`。
	base string

	mu    sync.Mutex
	files map[string][]string // 数据集 -> parquet 文件列表（带缓存）
	// filesAt 是写缓存时该数据集**目录**的 mtime；目录变了（新增/删除分区）
	// 就必须重列 —— 否则进程不重启就永远看不到新一天的分区。
	filesAt map[string]time.Time
	// filesSeen 是上次重列的时间，作为 TTL 兜底（应对 mtime 精度不足的文件系统）。
	filesSeen map[string]time.Time

	// daily_bars 的日期清单缓存。
	//
	// 只有当分区名**不是**日期时才需要（真实湖是按日分区 `trade_date=2016-01-04`，
	// 直接解析目录名即可；测试/部分数据集按年分区 `trade_date=2026`，才要读内容）。
	statusMu    sync.Mutex
	statusCache []DatasetStatus
	statusAt    time.Time

	barDatesMu sync.Mutex
	barDates   []int64
	// barDatesLoaded 表示 barDates 已就绪；barDatesDirMod 记下当时的目录 mtime ——
	// 目录变了（新增/删除交易日分区）就必须重列，否则进程不重启就永远答旧日期。
	barDatesLoaded bool
	barDatesDirMod time.Time
	barDatesAt     time.Time

	// 0.25 湖的 daily_bars/_mixed：一天一个 parquet，文件名是哈希、不含日期。
	// 这里按 parquet footer 的 trade_date 统计建"日期 → 文件"索引。
	mixedLoaded bool
	mixedDirMod time.Time
	mixedIdx    []mixedDay

	// coveredDates 是非 _mixed 分区已经覆盖的交易日（月份分区优先于 _mixed）。
	coveredLoaded bool
	coveredDirMod time.Time
	coveredAt     time.Time
	coveredDates  map[int64]bool

	// overlapDates 是 _mixed 与月份分区同时包含的交易日。这些日期两份文件都要读，
	// 但行要按 (代码, 日期) 去重 —— 逻辑数据集就是"并集 + 去重"。
	overlapLoaded bool
	overlapAt     time.Time
	overlapSet    map[int64]bool

	// 非日线数据集的 _mixed 年份索引（valuation_metrics 等）：文件名无日期，
	// 按 parquet footer 的 trade_date 折算年份，供 FilesForYears 裁剪。
	mixedYearMu    sync.Mutex
	mixedYearCache map[string]map[string]int
	mixedYearMod   map[string]time.Time

	// recentBarDate / recentBarFP / recentBarAt：LatestTradeDate 的定向缓存（只扫最新分区）。
	recentBarDate int64
	recentBarFP   string
	recentBarAt   time.Time
	// partsCache / partsAt：daily_bars 的分区目录列表缓存。
	// 列 6000+ 个目录在 NAS 上不是免费的，而 LatestTradeDate / BarPartitionDates
	// 会被反复调用（按持仓、按股票），必须缓存。
	partsCache []barPartitionDir
	partsAt    time.Time
	// partsDirMod 是缓存分区列表时 daily_bars 目录的 mtime：目录变了（新增一天）
	// 必须立刻重列，不能等 TTL。
	partsDirMod time.Time

	// 静态数据集缓存：内容几乎不变，读一次就留着
	instruments []InstrumentRow
	industries  []IndustryMemberRow
	sectors     []SectorMemberRow
	// industryIdx 是 industry_members 的**按体系/按快照**索引（见 industryasof.go）。
	// 与上面的 industries（"每只票最新一条"）是两个用途：
	// 那个服务"看当下"，这个服务"某一天它属于哪个行业"。
	industryIdx *industryIndex

	// 复权因子缓存（`meta/adj_factors_cache`），见 adjfactor.go。
	// adjMu 同时保护下面的公司行为缓存（两者都是一次性惰性载入）。
	adjMu sync.Mutex
	adj   *adjFactorCache

	// 公司行为缓存（`curated/corporate_actions`），见 corporateaction.go。
	corp *corporateActionCache
}

// Open 打开指定根目录的数据湖；root 为空时自动探测。
func Open(root string) *Lake {
	if root == "" {
		root = Detect()
	}
	return &Lake{
		root:           root,
		base:           detectBase(root),
		files:          map[string][]string{},
		filesAt:        map[string]time.Time{},
		filesSeen:      map[string]time.Time{},
		mixedYearCache: map[string]map[string]int{},
		mixedYearMod:   map[string]time.Time{},
	}
}

// detectBase 返回数据集根目录：0.25 布局用 lake/data/main，旧布局用 curated。
// 两者同时存在时优先湖目录（0.25 是当前发布版本，curated 可能只是旧备份）；
// 但湖目录里一个数据集都没有时（升级中断）回退旧目录，避免把空湖当数据源。
func detectBase(root string) string {
	if root == "" {
		return ""
	}
	lake := filepath.Join(root, "lake", "data", "main")
	if hasAnyDatasetDir(lake) {
		return lake
	}
	if info, err := os.Stat(filepath.Join(root, "curated")); err == nil && info.IsDir() {
		return filepath.Join(root, "curated")
	}
	return ""
}

// hasAnyDatasetDir 判断目录下是否至少有一个数据集子目录（跳过 `_` 开头的内部目录）。
func hasAnyDatasetDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), "_") {
			return true
		}
	}
	return false
}

// Detect 依次探测环境变量与常见路径，返回第一个存在数据集根目录的位置。
func Detect() string {
	if env := strings.TrimSpace(os.Getenv("FREESTOCK_CNLAKE")); env != "" {
		if detectBase(env) != "" {
			return env
		}
	}
	for _, candidate := range defaultRoots {
		if detectBase(candidate) != "" {
			return candidate
		}
	}
	return ""
}

// Root 返回当前使用的数据湖根目录（可能为空）。
func (l *Lake) Root() string { return l.root }

// Available 判断数据湖是否可用。
func (l *Lake) Available() bool { return l.base != "" }

// DatasetDir 返回某个数据集的数据目录。
func (l *Lake) DatasetDir(name string) string {
	if l.base == "" {
		return ""
	}
	return filepath.Join(l.base, name)
}

// HasDataset 判断数据集目录是否存在。
func (l *Lake) HasDataset(name string) bool {
	dir := l.DatasetDir(name)
	if dir == "" {
		return false
	}
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

// Datasets 列出数据集根下已有的数据集名。
func (l *Lake) Datasets() []string {
	if l.base == "" {
		return nil
	}
	entries, err := os.ReadDir(l.base)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), "_") {
			out = append(out, entry.Name())
		}
	}
	sort.Strings(out)
	return out
}

// DatasetFiles 列出某个数据集下的所有 parquet 文件（结果带缓存）。
// DatasetFiles 列出某数据集下的全部 parquet 文件（带缓存）。
//
// ## 缓存必须能被"数据湖长了新分区"打破
//
// 这里原本是**永久缓存**（`l.files[name]` 一旦写入就不再失效），
// 于是有一个很难发现的后果：
//
//	进程启动后第一次列目录 → 缓存 2616 个分区；
//	日更落下新一天的 `trade_date=2026-10-15` 分区；
//	之后所有读取仍然只看那 2616 个文件 —— **直到进程重启**。
//
// 用户报告的现象正是它："软件重新打开能读到最新数据，一直开着就一直读缓存"。
// 更隐蔽的是它还绕过了下游的失效机制：`SourceSignature` 与
// `LatestPartitionDate` 都建立在"文件列表"之上，列表是旧的，
// 就永远算不出"源变了"，于是"按股票"派生缓存也一直被认为是覆盖到最新的。
//
// ## 用目录 mtime 做失效判据（而不是 TTL）
//
// 新增/删除分区会改变**数据集目录**的 mtime，而它的 stat 只要微秒级 ——
// 比重新 WalkDir 2616 个文件（实测 26~350ms）便宜三个数量级。
// 所以每次调用都探测一次目录 mtime，不一致就重列。
//
// 再加一道 `datasetFilesTTL` 兜底：极端情况下（文件系统 mtime 精度不足、
// 或者目录 mtime 因写入子文件而被"刷新成相同值"）也能在 TTL 内恢复正确。
const datasetFilesTTL = 30 * time.Second

func (l *Lake) DatasetFiles(name string) []string {
	dir := l.DatasetDir(name)
	info, err := os.Stat(dir)
	dirMod := time.Time{}
	if err == nil {
		dirMod = info.ModTime()
	}

	l.mu.Lock()
	cached, ok := l.files[name]
	at := l.filesAt[name]
	seen := l.filesSeen[name]
	l.mu.Unlock()
	if ok {
		// 目录 mtime 没变时也要周期性重列：0.25 湖把当月数据写在 `2026-12/` 里，
		// 新增文件只改月份目录的 mtime，不改 daily_bars 的 mtime —— 只靠 mtime
		// 会一直答旧文件列表（直到进程重启）。
		if dirMod.Equal(at) {
			if !seen.IsZero() && time.Since(seen) < datasetFilesTTL {
				return cached
			}
		} else if !seen.IsZero() && time.Since(seen) < datasetFilesTTL {
			// mtime 变了，但刚重列过：避免频繁 WalkDir（写入期目录 mtime 会抖动）。
			return cached
		}
	}

	found := make([]string, 0, 64)
	filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".parquet") {
			found = append(found, path)
		}
		return nil
	})
	// 0.27 的分区目录里会同时留多份发布文件：`part-merged.*` 是整合后的
	// 当前版本，`part-<hash>.<hash>` 是更早的增量版本；逻辑数据集以
	// `part-merged` 为准。读取端按"先读到者胜"去重，所以把它排在最前。
	sort.SliceStable(found, func(i, j int) bool {
		ri, rj := barFileRank(found[i]), barFileRank(found[j])
		if ri != rj {
			return ri < rj
		}
		return found[i] < found[j]
	})

	l.mu.Lock()
	l.files[name] = found
	l.filesAt[name] = dirMod
	l.filesSeen[name] = time.Now()
	l.mu.Unlock()
	return found
}

// isMixedPath 判断文件是否位于数据集的 `_mixed/` 目录下。
func isMixedPath(path string) bool {
	return strings.Contains(filepath.ToSlash(path), "/_mixed/")
}

// barFileRank 决定同一分区里多份发布文件的读取优先级：
// `part-merged.*`（整合后的当前版本）在前，`_mixed` 次之，其余增量文件最后。
func barFileRank(path string) int {
	if strings.HasPrefix(filepath.Base(path), "part-merged") {
		return 0
	}
	if isMixedPath(path) {
		return 1
	}
	return 2
}

// InvalidateDatasetFiles 丢弃"数据湖有哪些文件/哪些分区"的缓存。
//
// ⚠ **两份缓存都要清**，因为它们服务的是同一个问题的两半：
//
//	files / filesAt / filesSeen  → DatasetFiles：有哪些 parquet 文件
//	barDates / barDatesDirMod    → BarPartitionDates：有哪些交易日分区
//
// 只清前者是不够的：`LatestTradeDate` 与 `LatestPartitionDate` 都走
// `BarPartitionDates`，而 service 层判定"按股票缓存是否已覆盖到最新"
// （`symbolCacheState` 的 covered）正是拿它跟构建水位比的。
// 分区日期还停在旧值 → covered 继续成立 → K 线继续读缓存。
//
// 数据更新（cne）结束后由 `StockService.InvalidateDerivedCaches` 调用。
// 注意：即使不调用它，这两份缓存也会靠目录 mtime 自己发现新分区
// （见 DatasetFiles 的说明）—— 这个方法只是让"刚更新完"这条路径不依赖探测。
func (l *Lake) InvalidateDatasetFiles() {
	l.mu.Lock()
	l.files = map[string][]string{}
	l.filesAt = map[string]time.Time{}
	l.filesSeen = map[string]time.Time{}
	l.mu.Unlock()

	// 分区日期缓存用另一把锁，单独清（不嵌套持锁）
	l.barDatesMu.Lock()
	l.barDates = nil
	l.barDatesLoaded = false
	l.barDatesDirMod = time.Time{}
	l.barDatesAt = time.Time{}
	// 「最新交易日」和分区目录列表也缓存过，必须一起清 ——
	// 否则 cne 更新完成的回调之后，LatestTradeDate 还会在 TTL 内答旧日期。
	l.recentBarDate = 0
	l.recentBarFP = ""
	l.recentBarAt = time.Time{}
	l.partsCache = nil
	l.partsAt = time.Time{}
	l.partsDirMod = time.Time{}
	// _mixed 日期索引与"已覆盖日期"也依赖文件系统，必须一起失效。
	l.mixedLoaded = false
	l.mixedDirMod = time.Time{}
	l.mixedIdx = nil
	l.coveredLoaded = false
	l.coveredDirMod = time.Time{}
	l.coveredAt = time.Time{}
	l.coveredDates = nil
	l.overlapLoaded = false
	l.overlapAt = time.Time{}
	l.overlapSet = nil
	l.barDatesMu.Unlock()

	l.mixedYearMu.Lock()
	l.mixedYearCache = map[string]map[string]int{}
	l.mixedYearMod = map[string]time.Time{}
	l.mixedYearMu.Unlock()
}

// Partition 是数据集下的一个分区目录，例如 report_period=2024Q4。
type Partition struct {
	Key   string `json:"key"`   // 分区字段名，如 report_period
	Value string `json:"value"` // 分区值，如 2024Q4
	Files int    `json:"files"`
}

// Partitions 列出数据集的分区。cnequity 按报告期/日期分区存放 parquet，
// 先看分区就能知道有哪些报告期，代价极低（不用读文件内容）。
func (l *Lake) Partitions(name string) []Partition {
	dir := l.DatasetDir(name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	out := make([]Partition, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		key, value := partitionKeyValueFor(name, entry.Name())
		if value == "" {
			continue
		}
		files := 0
		filepath.WalkDir(filepath.Join(dir, entry.Name()), func(path string, item fs.DirEntry, err error) error {
			if err == nil && !item.IsDir() && strings.HasSuffix(item.Name(), ".parquet") {
				files++
			}
			return nil
		})
		out = append(out, Partition{Key: key, Value: value, Files: files})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Value < out[j].Value })
	return out
}

// DatasetStatus 描述一个数据集的可用情况。
type DatasetStatus struct {
	Name       string      `json:"name"`
	Exists     bool        `json:"exists"`
	Files      int         `json:"files"`
	Rows       int64       `json:"rows"`
	LatestDate int64       `json:"latestDate"` // 仅在探测到日期列时有值
	Partitions []Partition `json:"partitions"`
	Error      string      `json:"error"`
}

// Status 汇总财务相关数据集的可用情况。
// Status 返回财务相关数据集的状态。
//
// ⚠ **带缓存**。`DatasetStatus` 为了数行数会把数据集的**每个 parquet 文件
// 都打开一次**读 footer（`financial_statement_items` 就是 102 个文件），
// 而财务页**每次查询都会调 Status** —— 实测这一项占了财务查询约 1.7 秒
// 里的一大部分，且它跟"查哪只股票"完全无关。
//
// 数据集状态只在重新同步后才会变，所以用 TTL 缓存；
// 切换数据湖根目录时调 `InvalidateStatus` 主动失效。
func (l *Lake) Status(ctx context.Context) []DatasetStatus {
	l.statusMu.Lock()
	defer l.statusMu.Unlock()
	if l.statusCache != nil && time.Since(l.statusAt) < statusTTL {
		out := make([]DatasetStatus, len(l.statusCache))
		copy(out, l.statusCache)
		return out
	}

	// 各数据集之间互不依赖 —— 并行算，别一个个排队
	out := make([]DatasetStatus, len(financeDatasets))
	var wg sync.WaitGroup
	for i, name := range financeDatasets {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			out[i] = l.DatasetStatus(name)
		}(i, name)
	}
	wg.Wait()

	l.statusCache = out
	l.statusAt = time.Now()
	cached := make([]DatasetStatus, len(out))
	copy(cached, out)
	return cached
}

// InvalidateStatus 让状态缓存失效（数据湖根目录变了、或刚同步完时调用）。
func (l *Lake) InvalidateStatus() {
	l.statusMu.Lock()
	l.statusCache = nil
	l.statusAt = time.Time{}
	l.statusMu.Unlock()
}

// statusTTL 是数据集状态缓存的存活时间。
const statusTTL = 60 * time.Second

// DatasetStatus 统计单个数据集：文件数、总行数、分区、最新的日期列值。
func (l *Lake) DatasetStatus(name string) DatasetStatus {
	status := DatasetStatus{Name: name}
	files := l.DatasetFiles(name)
	status.Files = len(files)
	status.Exists = len(files) > 0
	if !status.Exists {
		return status
	}
	status.Partitions = l.Partitions(name)

	for _, path := range files {
		handle, err := openParquet(path)
		if err != nil {
			status.Error = err.Error()
			continue
		}
		status.Rows += handle.file.NumRows()
		handle.Close()
	}
	status.LatestDate = l.latestDate(name)
	return status
}

// LatestDatasetDate 导出 latestDate，供新鲜度检查使用。
//
// 只扫最后两个文件 —— 判断"落后没有"只需要最大值，
// 不该为了一个展示值把整库读一遍。
func (l *Lake) LatestDatasetDate(name string) int64 {
	return l.latestDate(name)
}

// TradingCalendar 返回日历里**所有交易日**（YYYYMMDD 升序）。
//
// 用于判断"按日历该有哪些交易日、实际缺了哪几天" —— 这是方案 §2.2/§2.3
// 里漏日补跑的关键：普通日更和 --stale-only 都不覆盖日行情缺口，
// 只有按日历逐日执行 `--trade-date` 才能补上。
func (l *Lake) TradingCalendar() ([]int64, error) {
	type calendarRow struct {
		TradeDate int32 `parquet:"trade_date,date"`
		IsTrading bool  `parquet:"is_trading"`
	}
	rows, err := readTyped[calendarRow](l.DatasetFiles("trading_calendar"), func(row *calendarRow) bool {
		return row.IsTrading
	})
	if err != nil {
		return nil, fmt.Errorf("cnlake: 读取 trading_calendar 失败：%w", err)
	}
	seen := make(map[int64]bool, len(rows))
	out := make([]int64, 0, len(rows))
	for _, row := range rows {
		date := daysToDate(row.TradeDate)
		if date <= 0 || seen[date] {
			continue
		}
		seen[date] = true
		out = append(out, date)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// latestDate 从数据集里找出最大的日期列值（YYYYMMDD）。
// 只扫最后两个文件，够用且不会为了一个展示值把整库读一遍。
func (l *Lake) latestDate(name string) int64 {
	files := l.DatasetFiles(name)
	if len(files) == 0 {
		return 0
	}
	if len(files) > 2 {
		files = files[len(files)-2:]
	}

	latest := int64(0)
	for _, path := range files {
		rows, err := readParquet(path, 0)
		if err != nil {
			continue
		}
		for _, row := range rows {
			for key, value := range row {
				if !strings.HasSuffix(key, "_date") && key != "report_period" {
					continue
				}
				if num, ok := toDateNumber(value); ok && num > latest {
					latest = num
				}
			}
		}
	}
	return latest
}

// toDateNumber 把日期值折算成可比较的 YYYYMMDD。
// 支持 20240131 这类整数、2024-01-31 这类字符串、以及 "2024Q4" 这类报告期。
func toDateNumber(value any) (int64, bool) {
	switch typed := value.(type) {
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	case int32:
		return int64(typed), true
	case float64:
		return int64(typed), true
	case string:
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, typed)
		if len(digits) >= 6 {
			var num int64
			fmt.Sscanf(digits[:min(8, len(digits))], "%d", &num)
			return num, true
		}
	}
	return 0, false
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Rows 读取某个数据集的行（limit <= 0 表示不限）。
//
// 返回的 map 键为 parquet 的列名；DATE 列折算成 YYYYMMDD 整数，
// 其它数值/字符串按原始类型返回。
func (l *Lake) Rows(name string, limit int) ([]map[string]any, error) {
	files := l.DatasetFiles(name)
	if len(files) == 0 {
		return nil, fmt.Errorf("cnlake: 数据集 %s 尚未入库", name)
	}

	var out []map[string]any
	for _, path := range files {
		rows, err := readParquet(path, remaining(limit, len(out)))
		if err != nil {
			return out, err
		}
		out = append(out, rows...)
		if limit > 0 && len(out) >= limit {
			return out[:limit], nil
		}
	}
	return out, nil
}

func remaining(limit, got int) int {
	if limit <= 0 {
		return 0
	}
	left := limit - got
	if left < 0 {
		return 0
	}
	return left
}

// StatementItem 是财务报表的一个科目行（financial_statement_items 的扁平化视图）。
type StatementItem struct {
	Symbol        string  `json:"symbol"`
	ReportPeriod  string  `json:"reportPeriod"`
	StatementType string  `json:"statementType"`
	ItemCode      string  `json:"itemCode"`
	ItemValue     float64 `json:"itemValue"`
	AnnounceDate  int64   `json:"announceDate"`
	Source        string  `json:"source"`
}

// financeStatementRow 是 `financial_statement_items` 的**读取投影**。
//
// ⚠ 只声明需要的列 —— parquet-go 的 GenericReader[T] 只读结构体里出现的字段，
// 这就是**列裁剪**。原来的实现走动态 map 路径：读全部 13 列，
// 还要为**每一行**建一个 map。这张表 880 万行 / 498 MB，
// 实测单股查询要 17.5 秒；文档里 DuckDB（有列裁剪 + 行组统计）只要 0.38 秒。
type financeStatementRow struct {
	Symbol        string  `parquet:"symbol"`
	ReportPeriod  string  `parquet:"report_period"`
	StatementType string  `parquet:"statement_type"`
	ItemCode      string  `parquet:"item_code"`
	ItemValue     float64 `parquet:"item_value"`
	AnnounceDate  int32   `parquet:"announce_date,date"`
	Source        string  `parquet:"source"`
}

// StatementItems 读取某只股票的财报科目。
// symbol 支持 600519 与 600519.SH 两种写法。
//
// 三点优化（对照原来的"全列读 + 读完再筛 + 串行"）：
//  1. **列裁剪**：只读 7 列（见 financeStatementRow）
//  2. **读取时过滤**：keep 在解出一行时就判 symbol，不再物化 880 万个 map
//  3. **并发读**：102 个季度分区交给 readTyped 的有界工作池
//
// 注意分区键是 report_period（按季度），**不是 symbol** ——
// 单股查询仍要扫全部分区文件，这一层削减不掉。
//
// 实测：17.5s → 2.1s（结果条数一致）。
func (l *Lake) StatementItems(ctx context.Context, symbol string, limit int) ([]StatementItem, error) {
	const dataset = "financial_statement_items"
	if !l.HasDataset(dataset) {
		return nil, fmt.Errorf("cnlake: %s 尚未入库", dataset)
	}

	bare := strings.SplitN(strings.ToUpper(symbol), ".", 2)[0]
	files := l.DatasetFiles(dataset)
	if len(files) == 0 {
		return nil, nil
	}

	match := func(row *financeStatementRow) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		code := strings.SplitN(strings.ToUpper(row.Symbol), ".", 2)[0]
		return code == bare
	}

	// ⚠ **limit > 0 时从最新分区往回读**。
	//
	// 原来是从 `report_period=2001Q1` 往新读、凑够 limit 就停 ——
	// 于是"最新 200 条"实际拿到的是 **2001Q2~2003Q2**（实测），
	// 界面上根本看不到近期财报。
	//
	// 而且限流也没省下时间：读 200 条 2.2s、读全部 2801 条 3.0s（只差 1.4 倍），
	// 说明耗时几乎全花在"打开并扫描分区文件"的固定开销上，与数据量无关。
	//
	// 反过来读：只碰最新几个分区，**既快又对**。
	var rows []financeStatementRow
	if limit > 0 {
		for start := len(files) - 1; start >= 0 && len(rows) < limit; start -= 8 {
			stop := start - 8
			if stop < 0 {
				stop = 0
			}
			batch, err := readTyped[financeStatementRow](files[stop:start+1], match)
			if err != nil {
				return nil, err
			}
			rows = append(rows, batch...)
		}
		// 与原来一样按期间**升序**输出（调用方按顺序展示）
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].ReportPeriod < rows[j].ReportPeriod })
	} else {
		var err error
		rows, err = readTyped[financeStatementRow](files, match)
		if err != nil {
			return nil, err
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	out := make([]StatementItem, 0, len(rows))
	for _, row := range rows {
		item := StatementItem{
			Symbol:        row.Symbol,
			ReportPeriod:  row.ReportPeriod,
			StatementType: row.StatementType,
			ItemCode:      row.ItemCode,
			ItemValue:     row.ItemValue,
			Source:        row.Source,
		}
		if row.AnnounceDate > 0 {
			item.AnnounceDate = daysToDate(row.AnnounceDate)
		}
		out = append(out, item)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// parquet 底层读取
// ---------------------------------------------------------------------------

// parquetHandle 把 parquet.File 和它底层的文件句柄绑在一起。
// parquet.File 自己不带 Close，但底层的 os.File 必须关，否则会漏句柄。
type parquetHandle struct {
	file *parquet.File
	raw  *os.File
}

func (h *parquetHandle) Close() error { return h.raw.Close() }

func openParquet(path string) (*parquetHandle, error) {
	raw, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := raw.Stat()
	if err != nil {
		raw.Close()
		return nil, err
	}
	parsed, err := parquet.OpenFile(raw, info.Size())
	if err != nil {
		raw.Close()
		return nil, err
	}
	return &parquetHandle{file: parsed, raw: raw}, nil
}

// readParquet 按 schema 动态把 parquet 行读成 map。limit <= 0 表示不限。
func readParquet(path string, limit int) ([]map[string]any, error) {
	handle, err := openParquet(path)
	if err != nil {
		return nil, err
	}
	defer handle.Close()

	schema := handle.file.Schema()
	fields := schema.Fields()
	names := make([]string, len(fields))
	dateColumns := make([]bool, len(fields))
	for i, field := range fields {
		names[i] = field.Name()
		dateColumns[i] = isDateField(field)
	}

	reader := parquet.NewReader(handle.file)
	defer reader.Close()

	const batch = 512
	out := make([]map[string]any, 0, batch)
	buffer := make([]parquet.Row, batch)

	for {
		if limit > 0 && len(out) >= limit {
			break
		}
		count, readErr := reader.ReadRows(buffer)
		for i := 0; i < count; i++ {
			row := buffer[i]
			record := make(map[string]any, len(names))
			for j, value := range row {
				if j >= len(names) {
					break
				}
				record[names[j]] = decodeValue(value, dateColumns[j])
			}
			out = append(out, record)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
		if readErr != nil {
			// io.EOF 是正常结束
			if readErr.Error() == "EOF" {
				break
			}
			return out, nil
		}
		if count == 0 {
			break
		}
	}
	return out, nil
}

func isDateField(field parquet.Field) bool {
	logical := field.Type().LogicalType()
	if logical == nil {
		return false
	}
	_, ok := logical.Value.(*format.DateType)
	return ok
}

func decodeValue(value parquet.Value, isDate bool) any {
	if value.IsNull() {
		return nil
	}
	switch value.Kind() {
	case parquet.Boolean:
		return value.Boolean()
	case parquet.Int32:
		raw := value.Int32()
		if isDate {
			return daysToDate(raw)
		}
		return int64(raw)
	case parquet.Int64:
		return value.Int64()
	case parquet.Float:
		return float64(value.Float())
	case parquet.Double:
		return value.Double()
	case parquet.ByteArray, parquet.FixedLenByteArray:
		return string(value.ByteArray())
	default:
		return value.String()
	}
}

// daysToDate 把 parquet 的 DATE（1970 起的天数）折算成 YYYYMMDD。
func daysToDate(days int32) int64 {
	t := time.Unix(0, 0).UTC().AddDate(0, 0, int(days))
	return int64(t.Year()*10000 + int(t.Month())*100 + t.Day())
}

// dateToDays 是 daysToDate 的逆运算：YYYYMMDD -> 1970 起的天数。
// 用来把 DATE 列的值和调用方给的日期做等值比较。
func dateToDays(date int64) int32 {
	if date <= 0 {
		return 0
	}
	year, month, day := int(date/10000), int(date/100%100), int(date%100)
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	return int32(t.Sub(time.Unix(0, 0).UTC()).Hours() / 24)
}

func asString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	default:
		return fmt.Sprint(typed)
	}
}

func asFloat(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case int32:
		return float64(typed)
	default:
		return 0
	}
}

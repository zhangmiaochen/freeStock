// Package service 暴露给前端调用的业务服务。
package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"freestock/internal/cnlake"
	"freestock/internal/config"
	"freestock/internal/market"
	"freestock/internal/stockdb"
)

const (
	// universeTTL 股票全量列表的缓存时长。
	universeTTL = 10 * time.Minute
	// boardsTTL 板块数据的缓存时长。
	boardsTTL = 30 * time.Minute
	// fetchWorkers 并发抓取行情的协程数（本机压测 64 并发约 3 秒可完成 7500 只）。
	fetchWorkers = 48
	// fallbackWorkers 补抓停牌股票的协程数。
	fallbackWorkers = 12
	// fallbackWindowDays 补抓时向前回溯的自然日天数。
	fallbackWindowDays = 45
	// progressInterval 每处理多少只股票上报一次进度。
	progressInterval = 200
	// maxDatedUniverses 历史全量快照最多缓存几个交易日。
	maxDatedUniverses = 4
)

// BoardCategoryOrder 是行业分类的展示顺序。
var BoardCategoryOrder = []string{"申万一级", "申万二级", "申万三级", "概念"}

// ---------------------------------------------------------------------------
// 前端数据结构
// ---------------------------------------------------------------------------

// DataSourceInfo 数据源信息。
type DataSourceInfo struct {
	Key     string `json:"key"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	Kind    string `json:"kind"`
	Current bool   `json:"current"`
}

// SourceStatus 数据源连通性检测结果。
type SourceStatus struct {
	URL     string `json:"url"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
	Total   int    `json:"total"`
	Elapsed string `json:"elapsed"`
}

// MarketInfo 市场分类信息。
type MarketInfo struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Group string `json:"group"`
	Count int    `json:"count"`
}

// StockItem 股票列表中的一行。
type StockItem struct {
	Code     string  `json:"code"`
	Name     string  `json:"name"`
	Market   string  `json:"market"`
	MarketCN string  `json:"marketCN"`
	Date     int64   `json:"date"`
	Close    float64 `json:"close"`
	PctChg   float64 `json:"pctChg"`
	Amount   float64 `json:"amount"`
	Turnover float64 `json:"turnover"`
	PeTTM    float64 `json:"peTTM"`
	PB       float64 `json:"pb"`
	TotalMV  float64 `json:"totalMV"`
	FloatMV  float64 `json:"floatMV"`
	VolRatio float64 `json:"volRatio"`
	IsST     bool    `json:"isST"`
	HasQuote bool    `json:"hasQuote"`
}

// StockUniverse 是全量股票列表快照。
type StockUniverse struct {
	SourceURL  string       `json:"sourceUrl"`
	SourceName string       `json:"sourceName"`
	TradeDate  int64        `json:"tradeDate"`
	LoadedAt   string       `json:"loadedAt"`
	Elapsed    string       `json:"elapsed"`
	Total      int          `json:"total"`
	WithQuote  int          `json:"withQuote"`
	Markets    []MarketInfo `json:"markets"`
	Stocks     []StockItem  `json:"stocks"`
}

// BoardCategoryInfo 行业分类（申万一级/二级/三级、概念）。
type BoardCategoryInfo struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// BoardInfo 单个行业/概念板块。
type BoardInfo struct {
	Code     string   `json:"code"`
	Name     string   `json:"name"`
	Category string   `json:"category"`
	Type     string   `json:"type"`
	Source   string   `json:"source"`
	Count    int      `json:"count"`
	Symbols  []string `json:"symbols"`
}

// Progress 抓取进度事件负载。
type Progress struct {
	Phase string `json:"phase"`
	Done  int    `json:"done"`
	Total int    `json:"total"`
}

// ---------------------------------------------------------------------------
// 服务实现
// ---------------------------------------------------------------------------

// StockService 提供股票数据相关能力。
type StockService struct {
	cfg *config.Store

	clientMu sync.RWMutex
	provider Provider
	source   config.DataSource

	universeMu sync.Mutex
	// universeGen 是缓存代次。
	//
	// ⚠ **用原子量而不是用 `universeMu`**：`ClearCache`（每次切换数据源都会调）
	// 必须能在**不抢锁**的情况下让正在进行的加载作废 —— 否则切换会被一次
	// 几分钟的全量列表加载堵死（数据湖上按代码逐只读，可长达数分钟），
	// 用户看到的是「点了切换没反应」。
	universeGen atomic.Int64
	universe    *StockUniverse
	universeAt  time.Time

	boardsMu sync.Mutex
	boards   []stockdb.Board
	boardsAt time.Time

	// 板块区间行情用的"一批股票 × 一段区间"日线缓存（见 board_period.go）。
	//
	// ⚠ **不在这里加锁清空**：`ClearCache` 可能被一次十几秒的取数堵住，
	// 而切换数据源必须立刻返回（见 ClearCache 的说明）。
	// 作废交给 cache 里的 `gen`（数据源代次）判断。
	periodMu    sync.Mutex
	periodCache *boardPeriodCache

	// 市场温度用的指数历史（见 market_temperature.go）。
	// 同样不在 ClearCache 里死等锁 —— 用 `gen` 判断是否过期。
	tempMu    sync.Mutex
	tempCache *marketIndexCache

	// 指数/股票重名裸码的解析缓存：裸码 → 指数代码（空串 = 不是指数）。
	//
	// `000001` 既是平安银行也是上证指数，判断一次要点查询一次（见 resolveIndexSymbol），
	// 缓存下来避免每次打开这几只股票的 K 线都多查一遍。
	indexResolveMu    sync.Mutex
	indexResolveCache map[string]string

	// 缠论分析结果缓存：同一 (代码, 级别, 截止日, 配置) 重复加载右栏时直接复用，
	// 不必每次重算 6,000+ 根 K 线的分型/笔/中枢。
	chanMu    sync.Mutex
	chanCache map[string]*chanlunEntry

	// 搜索索引（代码/名称/拼音/首字母），随股票列表一起失效
	indexMu       sync.Mutex
	searchIdx     []searchEntry
	indexLoadedAt string
	// liteIdx / liteAt：**不依赖行情**的搜索索引（只来自 instruments）。
	// K 线页搜索框每敲一个字都会调 SearchStocks；如果为了搜索去加载全市场行情
	// （冷启动要读当期分区 + 估值索引，几百 MB、好几分钟），输入框就会卡死、
	// 内存飙升。搜索只需要代码/名称/拼音，这些 instruments 里都有。
	liteIdx []searchEntry
	liteAt  time.Time

	// 最新交易日缓存
	tradeDateMu sync.Mutex
	tradeDate   int

	// 行业/概念范围匹配（数据湖成员表，懒加载一次）
	scopeOnce   sync.Once
	scopeMatch  *ScopeMatcher
	tradeDateAt time.Time

	// 按交易日的历史全量快照（条件选股指定日期时用）。
	// 只保留最近 maxDatedUniverses 个，避免来回改日期把内存吃满。
	datedUniverseMu sync.Mutex
	datedUniverses  map[int]*StockUniverse

	// cnequity 数据湖（可选）：本地数据集没有财报，从这里补
	lakeMu sync.Mutex
	lake   *cnlake.Lake

	// 多期限性价比评估的缓存（见 valuation.go）。分三层，各自解决一个慢点：
	//
	//   valDataset  —— 从数据湖读进来的原始数据（15~21 秒）。只依赖 (评估日, 代次)，
	//                  所以改评估范围、切回页面都不该重读磁盘。
	//   valUniverse —— 全市场行业基准（约 4 秒，只依赖 (评估日, 代次)）。
	//   valCache    —— 最终报告（按 limit 分桶，30 分钟 TTL）。
	//
	// 与 periodCache 同理：**不在 ClearCache 里抢锁清空**，
	// 由条目里的 `gen`（数据源代次）判断是否过期。
	valMu       sync.Mutex
	valCache    *valuationCacheEntry
	valUniverse *valuationUniverseEntry
	valDataset  *valuationDatasetEntry
	valHistory  *valuationHistoryEntry
	// valStocks 是单只标的的完整评估缓存（详情页），见 GetStockValuation。
	valStocks map[string]*valuationStockEntry
}

// lake 返回 cnequity 数据湖句柄（惰性创建）。
func (s *StockService) lakeHandle() *cnlake.Lake {
	s.lakeMu.Lock()
	defer s.lakeMu.Unlock()
	if s.lake == nil {
		root := ""
		if s.cfg != nil {
			root = s.cfg.CnLakeRoot()
		}
		s.lake = cnlake.Open(root)
	}
	return s.lake
}

// NewStockService 创建服务。
func NewStockService(cfg *config.Store) *StockService {
	s := &StockService{cfg: cfg}

	kind := config.KindStockDB
	url := ""
	if cfg != nil {
		kind = cfg.DataSourceKind()
		url = cfg.DataSourceURL()
	}
	// 选的是数据湖但一个数据集都没有时退回 free-stockdb，
	// 否则界面会一片空白而用户不知道为什么
	if kind == config.KindCnLake && !s.lakeHandle().Available() {
		slog.Warn("配置的是本地数据湖，但没有找到可用的数据湖，暂时回退到 free-stockdb")
		kind, url = config.KindStockDB, ""
	}
	if kind == config.KindStockDB && url == "" {
		url = config.Presets[0].URL
	}
	s.applySource(kind, url)
	return s
}

// switchProvider 换掉行情来源并清掉由来源派生的缓存。
func (s *StockService) switchProvider(provider Provider, source config.DataSource) {
	s.clientMu.Lock()
	s.provider = provider
	s.source = source
	s.clientMu.Unlock()
	s.ClearCache()
}

// applySource 按类型装配行情来源。
func (s *StockService) applySource(kind, raw string) {
	s.clearChanlunCache()
	if kind == config.KindCnLake {
		lake := s.lakeHandle()
		s.clientMu.Lock()
		s.provider = s.newLakeProvider(lake)
		s.source = config.DataSource{
			Key:  "cnlake",
			Name: "本地数据湖（cnequity）",
			URL:  lake.Root(),
			Kind: config.KindCnLake,
		}
		s.clientMu.Unlock()
		return
	}
	s.applyURL(raw)
}

// newLakeProvider 构造数据湖行情源，并挂上「按股票」日线派生缓存。
//
// 缓存放在**配置目录**下（与 portfolio.db 同级）而不是写进用户的数据湖：
// 它是 freeStock 自己的缓存、可以随时删掉；按数据湖根目录分子目录，
// 换数据源不会互相串味。
func (s *StockService) newLakeProvider(lake *cnlake.Lake) Provider {
	provider := NewLakeProvider(lake)
	lakeProvider, ok := provider.(*lakeProvider)
	if !ok {
		return provider
	}
	lakeProvider.SetSymbolBarsCache(cnlake.NewSymbolBarsCache(s.symbolBarsCacheRoot(lake.Root())))
	return provider
}

// InvalidateDerivedCaches 让"由数据湖派生出来的缓存"立刻失效重建。
//
// 数据更新（cne）结束后由 CneUpdateService 回调到这里 —— 这样"缓存里永远是
// 最新的"不依赖"下一次查询时自己发现源分区指纹变了"。
//
// 只动派生缓存，不动全量行情快照（那个有自己的 10 分钟 TTL，且重建很贵）。
func (s *StockService) InvalidateDerivedCaches() {
	provider, _ := s.snapshot()
	if lake, ok := provider.(*lakeProvider); ok {
		lake.InvalidateSymbolBars()
		// ⚠ 还要丢弃**数据湖的文件/分区列表缓存**。
		//
		// 这两份缓存（`DatasetFiles` / `BarPartitionDates`）决定"最新交易日是哪天"
		// 与"有哪些分区"。它们现在都能靠目录 mtime 自己发现新分区，
		// 但刚更新完时显式清一次可以让"最新"立刻就位，不必等下一次探测 ——
		// 这也是用户报告问题的那条链路上最上游的一环。
		lake.lake.InvalidateDatasetFiles()
	}
	// 估值评估的数据全部来自数据湖：刚落了新数据（新财报 / 新股本 / 新除权）
	// 之后必须整体重算，否则详情页还会沿用旧财报算出来的分位。
	s.invalidateValuationCache()
	// K 线右栏的缠论结果也依赖日线与配置，数据更新后一起失效。
	s.clearChanlunCache()
}

// symbolBarsCacheRoot 返回「按股票」日线缓存的目录；拿不到配置目录时返回空（禁用缓存）。
func (s *StockService) symbolBarsCacheRoot(lakeRoot string) string {
	if s.cfg == nil || lakeRoot == "" {
		return ""
	}
	configPath := s.cfg.Path()
	if configPath == "" {
		return ""
	}
	// 目录名带一个根目录指纹：同一台机器上换数据湖不会读到对方的缓存
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.ToSlash(filepath.Clean(lakeRoot)))))
	name := fmt.Sprintf("%s-%x", filepath.Base(filepath.Clean(lakeRoot)), sum[:4])
	return filepath.Join(filepath.Dir(configPath), "cache", "bars-by-symbol", name)
}

func (s *StockService) applyURL(raw string) {
	normalized := normalizeURL(raw)
	if normalized == "" {
		normalized = stockdb.DefaultLocalURL
	}
	s.clientMu.Lock()
	s.provider = NewStockdbProvider(stockdb.NewClient(normalized), normalized)
	s.source = describeSource(normalized)
	s.clientMu.Unlock()
}

func (s *StockService) snapshot() (Provider, config.DataSource) {
	s.clientMu.RLock()
	defer s.clientMu.RUnlock()
	return s.provider, s.source
}

func (s *StockService) emit(name string, payload any) {
	app := application.Get()
	if app == nil || app.Event == nil {
		return
	}
	app.Event.Emit(name, payload)
}

// GetDataSources 返回可选的预设数据源列表。
func (s *StockService) GetDataSources() []DataSourceInfo {
	_, current := s.snapshot()

	// 数据湖预设的 URL 是当前探测到的根目录，界面上要让用户看得到
	lakeRoot := ""
	if s.cfg != nil {
		lakeRoot = s.cfg.CnLakeRoot()
	}
	detected := s.lakeHandle().Root()

	out := make([]DataSourceInfo, 0, len(config.Presets)+1)
	for _, preset := range config.Presets {
		url := preset.URL
		name := preset.Name
		if preset.Kind == config.KindCnLake {
			url = detected
			if url == "" && lakeRoot != "" {
				url = lakeRoot
			}
			if url == "" {
				name = "本地数据湖（未找到）"
			}
		}
		out = append(out, DataSourceInfo{
			Key:     preset.Key,
			Name:    name,
			URL:     url,
			Kind:    preset.Kind,
			Current: current.Key == preset.Key,
		})
	}
	if current.Key == "custom" {
		out = append(out, DataSourceInfo{
			Key:     "custom",
			Name:    "自定义数据源",
			URL:     current.URL,
			Kind:    current.Kind,
			Current: true,
		})
	}
	return out
}

// GetCurrentDataSource 返回当前生效的数据源。
func (s *StockService) GetCurrentDataSource() DataSourceInfo {
	_, current := s.snapshot()
	return DataSourceInfo{
		Key:     current.Key,
		Name:    current.Name,
		URL:     current.URL,
		Kind:    current.Kind,
		Current: true,
	}
}

// TestDataSource 探测某个来源是否可用（不改变当前数据源）。
// kind 为 config.KindCnLake 时检测数据湖；否则按 HTTP 地址探测 free-stockdb。
// TestDataSource 检测某个数据源是否可用（界面上「测试连通性」）。
//
// ⚠ 这个方法要**兜 panic**：它自己会去读数据湖（列目录、抽样读日线），
// 而这些操作在容器里最容易碰到"路径存在但读不出内容/文件正被写"的情况。
// 一旦 panic，net/http 会直接关连接，前端只看到 net::ERR_EMPTY_RESPONSE /
// Failed to fetch —— 用户拿不到任何信息，只能来问"连接失败"。
// SourceStatus 有 Message 字段，正好把 panic 内容显示出来。
func (s *StockService) TestDataSource(kind, rawURL string) (status SourceStatus) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("测试数据源时 panic（已兜住，转成可见信息）",
				"kind", kind, "url", rawURL,
				"panic", fmt.Sprint(r),
				"stack", string(debugStack()),
			)
			status = SourceStatus{
				URL:  rawURL,
				Kind: kind,
				OK:   false,
				Message: fmt.Sprintf("探测时发生内部错误：%v\n详情见容器日志（grep panic）。"+
					"这通常意味着读数据湖时崩了，而不是路径没配好", r),
			}
		}
	}()

	if kind == config.KindCnLake {
		return s.testLake(rawURL)
	}

	candidate := normalizeURL(rawURL)
	status = SourceStatus{URL: candidate, Kind: config.KindStockDB}
	if candidate == "" {
		status.Message = "地址无效，请填写形如 http://127.0.0.1:7899 的地址"
		return status
	}

	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	total, err := stockdb.NewClient(candidate).Ping(ctx)
	status.Elapsed = time.Since(started).Round(time.Millisecond).String()
	if err != nil {
		status.Message = err.Error()
		return status
	}
	status.OK = true
	status.Total = total
	status.Message = fmt.Sprintf("连接正常，共 %d 个证券代码", total)
	return status
}

// testLake 检测本地数据湖。
func (s *StockService) testLake(rawRoot string) SourceStatus {
	root := strings.TrimSpace(rawRoot)
	if root == "" && s.cfg != nil && s.cfg.CnLakeRoot() != "" {
		root = s.cfg.CnLakeRoot()
	}
	lake := cnlake.Open(root)
	status := SourceStatus{URL: lake.Root(), Kind: config.KindCnLake}

	if !lake.Available() {
		status.Message = "没有找到数据湖（需要包含 curated 子目录）。请设置数据湖根目录，或设置环境变量 FREESTOCK_CNLAKE。"
		return status
	}

	datasets := lake.Datasets()
	status.OK = true

	// 行情类数据集决定能不能当行情源用；一个都没有就只能当财务数据源
	hasBars := lake.HasDataset("daily_bars")
	hasInstruments := lake.HasDataset("instruments")
	status.Total = len(datasets)

	switch {
	case hasBars && hasInstruments:
		status.Message = fmt.Sprintf("数据湖可用，共 %d 个数据集；行情与标的齐备，可作为行情源", len(datasets))
		// ⚠ 只检查"目录结构"是不够的：容器里路径存在、但**读不出 parquet**
		//（没挂载对、权限不对、文件正在被 cne 写）时，页面照样"数据读取失败"，
		// 而这里会显示"可用"，非常误导。所以再跑一次真实的端到端探测。
		//
		// ⚠⚠ 探测必须有**硬超时**：如果 /vol2 这类挂载点已经僵死（NFS/SMB
		// 掉线、磁盘掉盘），底层系统调用会一直阻塞，ctx 根本管不到它。
		// 那样"测试连通性"就会像卡死一样永远不返回 —— 用户连一句报错都拿不到。
		probe, ok := probeWithHardTimeout(lake)
		if ok {
			status.Message += "；" + probe
		} else {
			status.OK = false
			status.Message += "；但读取探测失败：" + probe
		}
	case hasInstruments:
		status.Message = fmt.Sprintf("数据湖可用，共 %d 个数据集；但缺少 daily_bars（日线），暂时只能作为财务数据来源", len(datasets))
	default:
		status.Message = fmt.Sprintf("数据湖可用，共 %d 个数据集；缺少 instruments / daily_bars，暂时只能作为财务数据来源", len(datasets))
	}
	return status
}

// lakeProbeHardTimeout 是探测的墙钟上限。
//
// 比 probeLakeReadable 内部的 ctx 预算略长：正常慢一点能跑完，真卡死就立刻报。
const lakeProbeHardTimeout = 25 * time.Second

// probeWithHardTimeout 在**墙钟**层面兜住探测，避免僵死挂载让请求永不返回。
//
// 卡住的 goroutine 无法被强行取消（阻塞在系统调用里），会一直挂着；
// 这是有意的取舍：一个泄漏的 goroutine 换来"界面一定给出结论"。
// 重启容器即可清理，而用户不必再对着转圈猜。
func probeWithHardTimeout(lake *cnlake.Lake) (string, bool) {
	type result struct {
		text string
		ok   bool
	}
	ch := make(chan result, 1)
	go func() {
		text, ok := probeLakeReadable(lake)
		ch <- result{text: text, ok: ok}
	}()

	select {
	case r := <-ch:
		return r.text, r.ok
	case <-time.After(lakeProbeHardTimeout):
		return fmt.Sprintf("探测 %s 内没有返回：数据湖路径可能挂载僵死或磁盘无响应。"+
			"请在容器里执行 `timeout 10 ls <湖根>` 确认——若它也卡住，问题在挂载/磁盘，不在程序",
			lakeProbeHardTimeout), false
	}
}

// probeLakeReadable 真的去读一次日线，验证"路径存在"之外的可用性。
//
// 返回 (说明文字, 是否成功)。失败时的文字就是**真实原因**（权限/路径/文件半截），
// 直接展示给用户，省掉一轮"看起来配好了但读不出来"。
func probeLakeReadable(lake *cnlake.Lake) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	provider := NewLakeProvider(lake)

	tradeDate, err := provider.LatestTradeDate(ctx)
	if err != nil {
		return fmt.Sprintf("读不到最新交易日：%v", err), false
	}
	if tradeDate <= 0 {
		return "数据湖里没有任何日线分区", false
	}

	codes, err := provider.StockCodes(ctx)
	if err != nil {
		return fmt.Sprintf("读不到标的清单：%v", err), false
	}
	total := 0
	for _, list := range codes {
		total += len(list)
	}
	if total == 0 {
		return "标的清单为空", false
	}

	// 抽样两三只，确认 daily_bars 真能解析出来（这一步才会暴露权限/半截文件）
	//
	// ⚠ 这里**直接读湖**，不要走 provider.LatestQuotes：
	// 那条路径会触发「按股票日线缓存」的重建（几分钟的重活），
	// 让"点一下测试连通性"变成"后台开始跑重活" —— 不是诊断该有的副作用。
	sample := make([]string, 0, 3)
	for _, list := range codes {
		for _, code := range list {
			if len(sample) >= 3 {
				break
			}
			sample = append(sample, code)
		}
		if len(sample) >= 3 {
			break
		}
	}
	day := int64(tradeDate)
	rows, err := lake.DailyBarsInRange(sample, day, day)
	if err != nil {
		return fmt.Sprintf("最新交易日 %d，标的 %d 只，但抽样读日线失败：%v",
			tradeDate, total, err), false
	}
	if len(rows) == 0 {
		return fmt.Sprintf("最新交易日 %d（%d 只标的），但抽样 %d 只都没读到行情 —— "+
			"日线分区可能还没写到这一天，或文件正在被 cne 写入",
			tradeDate, total, len(sample)), false
	}
	return fmt.Sprintf("最新交易日 %d，标的 %d 只，抽样 %d 只取到 %d 行日线",
		tradeDate, total, len(sample), len(rows)), true
}

// lakeCanServeQuotes 判断数据湖能不能当行情源用。
// 只有标的清单不够，还必须有日线，否则列表里全是没行情的空壳。
func lakeCanServeQuotes(lake *cnlake.Lake) bool {
	return lake.HasDataset("instruments") && lake.HasDataset("daily_bars")
}

// SetDataSource 切换数据源；切换前会先做一次连通性检测。
func (s *StockService) SetDataSource(kind, rawURL string) (SourceStatus, error) {
	if kind == "" {
		kind = config.KindStockDB
	}

	status := s.TestDataSource(kind, rawURL)
	if !status.OK {
		return status, fmt.Errorf("数据源不可用：%s", status.Message)
	}

	if kind == config.KindCnLake {
		root := strings.TrimSpace(rawURL)

		// ⚠ **先探测校验、通过之后才落库换句柄。**
		//
		// 之前是「先把新根目录写进配置 → 再清掉已打开的 lake → 然后才校验」，
		// 校验失败直接 return。于是：
		//   ① 配置被留在**坏目录**上（`SetCnLakeRoot` 已写盘）
		//   ② 原来能用的 lake 句柄也被清掉了
		// → 所有依赖数据湖的功能（财报/股本/股东户数/概念范围/指数闸门）全废，
		//   而且前端把"当前源"标灰，**用户连切回去都做不到**。
		//
		// 现在用一个**临时**的 Lake 去探测，校验通过才动配置和句柄。
		probe := s.lakeHandle()
		if root != "" && probe.Root() != root {
			probe = cnlake.Open(root)
		}
		if !lakeCanServeQuotes(probe) {
			// 不切换：没有日线的话列表会是一片空白，不如直接说清楚。
			// 注意财务数据不受影响 —— 它们本来就一直从数据湖读。
			// **且此时配置与已有句柄都没被动过**，用户可以直接换别的源。
			return status, fmt.Errorf(
				"数据湖缺少 daily_bars（日线），无法作为行情源；" +
					"财报 / 股本结构 / 股东户数等仍会继续从数据湖读取。" +
					"请先让 cnequity 的 init 完成日线回填")
		}

		// ---- 校验通过，这时才真正换掉 ----
		if root != "" && s.cfg != nil {
			s.cfg.SetCnLakeRoot(root)
		}
		s.lakeMu.Lock()
		s.lake = probe
		s.lakeMu.Unlock()

		lake := probe
		s.switchProvider(s.newLakeProvider(lake), config.DataSource{
			Key:  "cnlake",
			Name: "本地数据湖（cnequity）",
			URL:  lake.Root(),
			Kind: config.KindCnLake,
		})
		if s.cfg != nil {
			s.cfg.SetDataSource(rawURL, config.KindCnLake)
		}
		slog.Info("切换数据源", "kind", config.KindCnLake, "root", lake.Root(), "datasets", status.Total)
		return status, nil
	}

	s.switchProvider(NewStockdbProvider(stockdb.NewClient(status.URL), status.URL), describeSource(status.URL))
	if s.cfg != nil {
		s.cfg.SetDataSource(status.URL, config.KindStockDB)
	}
	slog.Info("切换数据源", "kind", config.KindStockDB, "url", status.URL, "total", status.Total)
	return status, nil
}

// KlinePrefsInfo 把 K 线偏好和它的落盘位置一起返回，
// 这样界面上可以直接告诉用户「设置存在哪」。
type KlinePrefsInfo struct {
	Prefs config.KlinePrefs `json:"prefs"`
	// Saved 为 false 表示从未保存过，前端用默认值即可
	Saved      bool   `json:"saved"`
	ConfigPath string `json:"configPath"`
}

// GetKlinePrefs 读取 K 线页偏好（周期 / 复权 / 指标开关 / 指标参数 / 均线配置）。
func (s *StockService) GetKlinePrefs() KlinePrefsInfo {
	if s.cfg == nil {
		return KlinePrefsInfo{Prefs: config.DefaultKlinePrefs()}
	}
	prefs, saved := s.cfg.KlinePrefs()
	return KlinePrefsInfo{Prefs: prefs, Saved: saved, ConfigPath: s.cfg.Path()}
}

// SaveKlinePrefs 把 K 线页偏好写入配置文件，并回传落盘后的结果。
func (s *StockService) SaveKlinePrefs(prefs config.KlinePrefs) (KlinePrefsInfo, error) {
	if s.cfg == nil {
		return KlinePrefsInfo{}, fmt.Errorf("没有可用的配置文件，设置无法保存")
	}
	s.cfg.SetKlinePrefs(prefs)
	stored, _ := s.cfg.KlinePrefs()
	return KlinePrefsInfo{
		Prefs:      stored,
		Saved:      true,
		ConfigPath: s.cfg.Path(),
	}, nil
}

// GetConfigPath 返回配置文件路径，供界面展示。
func (s *StockService) GetConfigPath() string {
	if s.cfg == nil {
		return ""
	}
	return s.cfg.Path()
}

// ClearCache 清空内存缓存，下次请求会重新拉取。
//
// ⚠ **不能死等这些锁**。`switchProvider` 每次切换都调它，而
// `GetStockUniverse` 是**全程持 `universeMu`** 的（加载一次可能要几分钟，
// 数据湖上尤其慢）。如果这里用 `Lock()`，切换数据源就会一直卡到那次加载结束 ——
// 用户的复现步骤正是这样：切到数据湖 → 进股票列表（触发慢加载）→
// 回设置页点切换 → **没反应**。
//
// 所以改成：先**原子地推进代次**（让正在进行的加载不会写回旧源的数据），
// 再用 `TryLock` 顺手清一把；拿不到锁说明加载在进行，而它结束时会自己
// 发现代次变了并清空缓存（见 `GetStockUniverse`）。
func (s *StockService) ClearCache() {
	s.universeGen.Add(1)
	// 切数据源/清缓存后，缠论结果不能再复用（不同湖/不同数据源）。
	s.clearChanlunCache()

	if s.universeMu.TryLock() {
		s.universe = nil
		s.universeAt = time.Time{}
		s.universeMu.Unlock()
	}

	// 区间日线缓存可能很大（一次全市场 × 一段区间），顺手释放；
	// 拿不到锁说明正在取数，那份缓存的 gen 已经过期，下次构建时会被替换。
	if s.periodMu.TryLock() {
		s.periodCache = nil
		s.periodMu.Unlock()
	}

	// 指数历史（市场温度页）：同样是"拿不到锁就算了"，gen 已经过期。
	if s.tempMu.TryLock() {
		s.tempCache = nil
		s.tempMu.Unlock()
	}

	// 裸码 → 指数 的解析结果（切数据源后指数表可能不一样）
	s.indexResolveMu.Lock()
	s.indexResolveCache = nil
	s.indexResolveMu.Unlock()

	s.boardsMu.Lock()
	s.boards = nil
	s.boardsAt = time.Time{}
	s.boardsMu.Unlock()

	s.indexMu.Lock()
	s.searchIdx = nil
	s.indexLoadedAt = ""
	s.indexMu.Unlock()

	s.tradeDateMu.Lock()
	s.tradeDate = 0
	s.tradeDateAt = time.Time{}
	s.tradeDateMu.Unlock()
}

// universeQuoteBudget 是"取全量行情"这一步的预算。
//
// 超过它就先返回部分结果：页面能正常渲染，缺行情的那些显示「—」，
// 下一次刷新补齐。首次冷启动、或 cne 正在写同一批分区时会明显偏慢，
// 60s 是可接受的折中 —— 关键是**不要无限期挂着**。
const universeQuoteBudget = 60 * time.Second

// universeFallbackBudget 是"逐只回溯补抓停牌股票"的总预算。
//
// 实测过：缺 2526 只时逐只补抓跑了 10 分钟以上，把首屏彻底拖死。
// 这些票只是没有当日行情（退市/长期停牌），显示「—」即可，刷新会再试。
const universeFallbackBudget = 20 * time.Second

// GetStockUniverse 返回全量股票列表（含最新行情），refresh=true 时强制刷新。
//
// ⚠ 这里的锁**必须老老实实等**，不能"等不到就返回错误"。
//
// 原因是 wails 会把 Go 方法返回的 error 映射成 **HTTP 422**，
// 而前端拿到的是一个失败的 binding 调用 —— 页面直接白屏/报错，
// 用户看到的是"打不开"，完全无法据此判断"还在准备数据"。
//
// 请求超时这边已经解决（ServerOptions.WriteTimeout 默认不限制），
// 所以正确做法是：等构建完成，然后返回**真实数据**。
// 首次冷启动确实要等几十秒到几分钟，前端显示加载中是对的。
func (s *StockService) GetStockUniverse(refresh bool) (out *StockUniverse, err error) {
	// panic 会变成可显示的 error（否则前端只看到 ERR_EMPTY_RESPONSE）
	defer recoverAsError("GetStockUniverse", &err)

	s.universeMu.Lock()
	defer s.universeMu.Unlock()

	if !refresh && s.universe != nil && time.Since(s.universeAt) < universeTTL {
		return s.universe, nil
	}
	// 记下加载开始时的代次：加载期间若切换了数据源，结果就不能写回
	gen := s.universeGen.Load()

	started := time.Now()
	provider, source := s.snapshot()
	slog.Info("开始读取全量股票列表", "source", source.URL, "refresh", refresh)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	tradeDate, err := provider.LatestTradeDate(ctx)
	if err != nil {
		return nil, s.explainSourceError(err, source)
	}

	result, err := s.buildUniverse(ctx, provider, source, tradeDate, started)
	if err != nil {
		return nil, s.explainSourceError(err, source)
	}

	// 加载期间数据源换过 → 这份结果属于**旧源**，不能写进缓存，
	// 顺便把旧源的缓存清掉（`ClearCache` 因为抢不到锁，把这一步让给了这里）
	if s.universeGen.Load() != gen {
		s.universe = nil
		s.universeAt = time.Time{}
		return result, nil
	}

	s.universe = result
	s.universeAt = time.Now()

	// 顺手把最新交易日缓存起来，K 线页面就不用再查一次
	s.tradeDateMu.Lock()
	s.tradeDate = tradeDate
	s.tradeDateAt = time.Now()
	s.tradeDateMu.Unlock()

	slog.Info("股票列表就绪",
		"total", result.Total,
		"withQuote", result.WithQuote,
		"tradeDate", result.TradeDate,
		"markets", len(result.Markets),
		"elapsed", result.Elapsed,
		// 这个页面曾把"全市场 × 三十多年"的日线和估值读进内存导致容器卡死。
		// 把堆占用打出来，下次再出现类似问题能一眼看出是不是取数阶段涨的。
		"heapMB", heapAllocMB(),
	)
	return result, nil
}

// buildUniverse 按**指定交易日**抓全量行情并组装快照。
//
// 不碰缓存 —— 缓存策略交给调用方：最新快照用 s.universe，
// 历史快照（条件选股指定日期时）用 s.datedUniverses。
func (s *StockService) buildUniverse(
	ctx context.Context,
	provider Provider,
	source config.DataSource,
	tradeDate int,
	started time.Time,
) (*StockUniverse, error) {
	buckets, err := provider.StockCodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取股票代码失败：%w", err)
	}

	type target struct {
		code   string
		market string
	}
	targets := make([]target, 0, 8192)
	for _, list := range buckets {
		for _, code := range list {
			targets = append(targets, target{code: code, market: market.KeyOf(code)})
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("没有获取到任何证券代码，请确认 %s 的数据已同步", source.URL)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].code < targets[j].code })

	// ---- 第一轮：按交易日取点（走批量接口） ----
	s.emit("stock:progress", Progress{Phase: "quoting", Total: len(targets)})

	codes := make([]string, len(targets))
	for i, item := range targets {
		codes[i] = item.code
	}

	quotes := make([]*stockdb.Quote, len(targets))
	var (
		failed   atomic.Int64
		firstErr string
		errOnce  sync.Once
		done     atomic.Int64
	)

	// 取行情给一个**预算**：数据湖冷启动（尤其是 cne 正在写同一批分区时）
	// 可能远超前端能接受的等待时间。超时就带着"已拿到的部分"返回，
	// 页面照常渲染，缺行情的那些显示「—」，下次刷新补齐 ——
	// 总比转圈几分钟最后报 Failed to fetch 好。
	quoteCtx, cancelQuotes := context.WithTimeout(ctx, universeQuoteBudget)
	byCode, bulkErr := provider.LatestQuotes(quoteCtx, codes, tradeDate)
	cancelQuotes()
	if bulkErr != nil {
		slog.Warn("批量取行情未全部完成", "err", bulkErr, "got", len(byCode), "want", len(codes))
	}
	for i, code := range codes {
		if quote, ok := byCode[code]; ok && quote != nil {
			quotes[i] = quote
		}
		if n := done.Add(1); int(n)%progressInterval == 0 || int(n) == len(targets) {
			s.emit("stock:progress", Progress{Phase: "quoting", Done: int(n), Total: len(targets)})
		}
	}
	if bulkErr != nil && len(byCode) == 0 {
		failed.Add(int64(len(targets)))
		errOnce.Do(func() { firstErr = bulkErr.Error() })
	}

	if failed.Load() > 0 && failed.Load() == int64(len(targets)) {
		return nil, fmt.Errorf("获取行情失败：%s", firstErr)
	}

	// ---- 第二轮：为停牌等当日无数据的股票回溯补抓 ----
	misses := make([]int, 0, 256)
	for i, quote := range quotes {
		if quote == nil {
			misses = append(misses, i)
		}
	}
	// ⚠ 只有"极少数票没拿到"才值得逐只回溯补抓（那是停牌/新股）。
	// 实测：缺 2526 只时逐只补抓跑了 **10 分钟以上**（每只都要打开当期分区），
	// 而它们只是"退市/长期停牌的历史标的"，界面上显示「—」就够。
	// 所以阈值定得很小，并且整轮再套一个时间预算 —— 绝不允许它主导首屏。
	fallbackCap := len(targets) / 50
	if fallbackCap > 200 {
		fallbackCap = 200
	}
	if fallbackCap < 20 {
		fallbackCap = 20
	}
	if len(misses) > fallbackCap {
		slog.Info("跳过逐只回溯补抓：缺失代码过多（多是退市/停牌老标的）",
			"missing", len(misses), "total", len(targets), "cap", fallbackCap)
		misses = nil
	}
	if len(misses) > 0 {
		s.emit("stock:progress", Progress{Phase: "fallback", Total: len(misses)})
		windowStart := shiftDate(tradeDate, -fallbackWindowDays)
		// 整轮补抓再套一个时间预算：宁可少几只显示「—」，也不能让首屏等几分钟。
		fallbackCtx, cancelFallback := context.WithTimeout(ctx, universeFallbackBudget)
		defer cancelFallback()
		var fallbackDone atomic.Int64
		runWorkers(fallbackCtx, fallbackWorkers, len(misses), func(k int) {
			idx := misses[k]
			list, err := provider.QuoteRangeDesc(fallbackCtx, targets[idx].code, windowStart, tradeDate)
			if err == nil && len(list) > 0 {
				quotes[idx] = list[0]
			}
			if n := fallbackDone.Add(1); int(n)%progressInterval == 0 || int(n) == len(misses) {
				s.emit("stock:progress", Progress{Phase: "fallback", Done: int(n), Total: len(misses)})
			}
		})
	}

	// ---- 组装结果 ----
	stocks := make([]StockItem, 0, len(targets))
	counts := make(map[string]int, len(market.Definitions))
	withQuote := 0

	for i, item := range targets {
		counts[item.market]++
		row := StockItem{
			Code:     item.code,
			Market:   item.market,
			MarketCN: market.NameOf(item.market),
			Date:     int64(tradeDate),
		}
		if quote := quotes[i]; quote != nil {
			withQuote++
			row.HasQuote = true
			row.Name = quote.Name
			if quote.Date > 0 {
				row.Date = quote.Date
			}
			row.Close = quote.Close
			row.PctChg = quote.PctChg
			row.Amount = quote.Amount
			row.Turnover = quote.Turnover
			row.PeTTM = quote.PeTTM
			row.PB = quote.PB
			row.TotalMV = quote.TotalMV
			row.FloatMV = quote.FloatMV
			row.VolRatio = quote.VolRatio
			row.IsST = quote.IsST
		}
		stocks = append(stocks, row)
	}

	markets := make([]MarketInfo, 0, len(market.Definitions))
	for _, def := range market.Definitions {
		if count := counts[def.Key]; count > 0 {
			markets = append(markets, MarketInfo{Key: def.Key, Name: def.Name, Group: def.Group, Count: count})
		}
	}

	result := &StockUniverse{
		SourceURL:  source.URL,
		SourceName: source.Name,
		TradeDate:  int64(tradeDate),
		LoadedAt:   time.Now().Format(time.RFC3339),
		Elapsed:    time.Since(started).Round(time.Millisecond).String(),
		Total:      len(targets),
		WithQuote:  withQuote,
		Markets:    markets,
		Stocks:     stocks,
	}

	// 缓存与日志交给调用方：这个函数只管按 tradeDate 抓数据、组装快照
	return result, nil
}

// peekUniverse 返回当前缓存的最新快照（不触发加载）；缓存过期或为空时返回 nil。
func (s *StockService) peekUniverse() *StockUniverse {
	s.universeMu.Lock()
	defer s.universeMu.Unlock()
	if s.universe == nil || time.Since(s.universeAt) >= universeTTL {
		return nil
	}
	return s.universe
}

// explainSourceError 给"取不到行情"的错误补一句**可操作**的提示。
//
// 为什么需要：容器/NAS 部署时最常见的坑不是代码坏了，而是数据源仍指向
// `http://127.0.0.1:7899`（free-stockdb）—— 容器里的 127.0.0.1 是**容器自己**，
// 那里通常什么都没装，于是每个要行情的页面都失败，而报错只说"确认
// free-stockdb 已启动"，把人往错误方向带。
//
// 检测到本地数据湖时，直接把"应该切到本地数据湖"写进错误里。
func (s *StockService) explainSourceError(err error, source config.DataSource) error {
	if err == nil {
		return nil
	}
	if source.Kind != config.KindStockDB {
		return err
	}
	root := ""
	if s.cfg != nil {
		root = s.cfg.CnLakeRoot()
	}
	if root == "" {
		root = s.lakeHandle().Root()
	}
	if root == "" {
		return err
	}
	return fmt.Errorf("%w\n提示：检测到本地数据湖 %s。容器/NAS 上通常应切到「本地数据湖」"+
		"（设置 → 数据源 → 本地数据湖），而不是 free-stockdb —— 容器里的 127.0.0.1 是容器自己",
		err, root)
}

// universeOn 返回**指定交易日**的全量快照，供条件选股的历史筛选使用。
//
// 指定日期是很自然的需求：当天数据还没同步时，用户会想"按昨天的数据筛"。
// 结果按交易日缓存，避免来回改日期时反复抓同一份数据。
func (s *StockService) universeOn(
	ctx context.Context,
	provider Provider,
	source config.DataSource,
	tradeDate int,
) (*StockUniverse, error) {
	s.datedUniverseMu.Lock()
	defer s.datedUniverseMu.Unlock()

	if cached, ok := s.datedUniverses[tradeDate]; ok {
		return cached, nil
	}

	result, err := s.buildUniverse(ctx, provider, source, tradeDate, time.Now())
	if err != nil {
		return nil, err
	}

	// 只留最近几个交易日；筛选时来回改日期很常见，但没必要无限缓存
	if s.datedUniverses == nil || len(s.datedUniverses) >= maxDatedUniverses {
		s.datedUniverses = make(map[int]*StockUniverse, maxDatedUniverses)
	}
	s.datedUniverses[tradeDate] = result

	slog.Info("历史股票列表就绪",
		"tradeDate", tradeDate, "total", result.Total,
		"withQuote", result.WithQuote, "elapsed", result.Elapsed)
	return result, nil
}

// maxBoardsPerStock 是每只股票最多返回多少个板块名。
//
// 概念板块是多对多，热门股可能挂在几十个概念上。界面只显示前几个 + "+N"，
// 全量返回会让结果 payload 膨胀好几倍，所以这里截断。
// 排序按分类优先级（申万一级在最前），保证截断掉的都是最不重要的。
const maxBoardsPerStock = 12

// boardsForCodes 返回这些股票所属的板块名，按分类优先级排序。
//
// 与 screener.go 的 buildBoardMembership 分工不同：那个是给"按板块筛选"用的
// （要按条件求并集/交集），这个是给**结果展示**用的 —— 只需要名字，
// 而且只处理传入的代码，不对全市场建索引。
func (s *StockService) boardsForCodes(codes []string) (map[string][]string, error) {
	out := make(map[string][]string, len(codes))
	if len(codes) == 0 {
		return out, nil
	}

	want := make(map[string]struct{}, len(codes))
	for _, code := range codes {
		want[code] = struct{}{}
	}

	boards, err := s.loadBoards()
	if err != nil {
		return out, err
	}

	// 排序键必须跟着**每个板块条目**走，不能事后按名字查表 ——
	// 同名板块可以存在于不同分类（例如「石油石化」既是申万一级也可能是概念），
	// 用名字做 key 会让后遍历到的分类覆盖前面的优先级，排序就错了。
	collected := make(map[string][]boardEntry, len(codes))
	rank := boardCategoryRank()

	for _, board := range boards {
		boardRank := rank[board.Category]
		for _, symbol := range board.Symbols {
			if _, ok := want[symbol]; !ok {
				continue
			}
			collected[symbol] = append(collected[symbol], boardEntry{name: board.Name, rank: boardRank})
		}
	}

	for code, list := range collected {
		out[code] = orderBoardNames(list)
	}
	return out, nil
}

// boardEntry 是"某个板块名 + 它所属分类的优先级"。
type boardEntry struct {
	name string
	rank int
}

// orderBoardNames 按分类优先级排序、去重并截断。
//
// 抽成纯函数是为了能精确测试排序 —— 真实板块数据里同名板块跨分类存在，
// 用真实数据很难判断"排错了"还是"本来就没有行业分类"。
func orderBoardNames(entries []boardEntry) []string {
	// 按分类优先级排序（申万一级在最前），同级保持原有顺序
	sorted := make([]boardEntry, len(entries))
	copy(sorted, entries)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].rank < sorted[j].rank })

	names := make([]string, 0, min(len(sorted), maxBoardsPerStock))
	seen := make(map[string]struct{}, len(sorted))
	for _, item := range sorted {
		if _, dup := seen[item.name]; dup {
			continue
		}
		seen[item.name] = struct{}{}
		names = append(names, item.name)
		if len(names) >= maxBoardsPerStock {
			break
		}
	}
	return names
}

// boardCategoryRank 给出各分类的展示优先级（越小越靠前）。
func boardCategoryRank() map[string]int {
	rank := make(map[string]int, len(BoardCategoryOrder)+1)
	for i, name := range BoardCategoryOrder {
		rank[name] = i
	}
	return rank
}

// GetBoardCategories 返回可用的行业分类。
func (s *StockService) GetBoardCategories() ([]BoardCategoryInfo, error) {
	boards, err := s.loadBoards()
	if err != nil {
		return nil, err
	}

	counts := make(map[string]int)
	for _, board := range boards {
		counts[board.Category]++
	}

	out := make([]BoardCategoryInfo, 0, len(counts))
	for _, name := range BoardCategoryOrder {
		if count := counts[name]; count > 0 {
			out = append(out, BoardCategoryInfo{Key: name, Name: name, Count: count})
			delete(counts, name)
		}
	}
	if len(counts) > 0 {
		rest := make([]string, 0, len(counts))
		for name := range counts {
			rest = append(rest, name)
		}
		sort.Strings(rest)
		for _, name := range rest {
			out = append(out, BoardCategoryInfo{Key: name, Name: name, Count: counts[name]})
		}
	}
	return out, nil
}

// GetBoards 返回指定行业分类下的全部板块，category 为空时返回所有板块。
func (s *StockService) GetBoards(category string) ([]BoardInfo, error) {
	boards, err := s.loadBoards()
	if err != nil {
		return nil, err
	}

	out := make([]BoardInfo, 0, len(boards))
	for _, board := range boards {
		if category != "" && board.Category != category {
			continue
		}
		out = append(out, BoardInfo{
			Code:     board.Code,
			Name:     board.Name,
			Category: board.Category,
			Type:     board.Type,
			Source:   board.Source,
			Count:    len(board.Symbols),
			Symbols:  board.Symbols,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (s *StockService) loadBoards() ([]stockdb.Board, error) {
	s.boardsMu.Lock()
	defer s.boardsMu.Unlock()

	if s.boards != nil && time.Since(s.boardsAt) < boardsTTL {
		return s.boards, nil
	}

	provider, _ := s.snapshot()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	boards, err := provider.Boards(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取板块数据失败：%w", err)
	}
	// 兜一层去重：数据源可能给出重复成分（本机数据湖曾把按 as_of_date 分区的
	// 多份快照当成并集，同一只股票在一个板块里出现 3 次）。重复成分不只是
	// 界面上重复几行 —— 它会让板块成分数被放大、板块成交额/流通市值被重复累加。
	boards, removed := dedupeBoardSymbols(boards)
	if removed > 0 {
		slog.Warn("板块成分里有重复代码，已去重", "removed", removed, "boards", len(boards))
	}
	s.boards = boards
	s.boardsAt = time.Now()
	slog.Info("板块数据就绪", "boards", len(boards))
	return boards, nil
}

// dedupeBoardSymbols 去掉每个板块成分里的重复代码（保留首次出现的顺序），
// 同时丢掉空代码；返回去掉的成分个数。
func dedupeBoardSymbols(boards []stockdb.Board) ([]stockdb.Board, int) {
	removed := 0
	for i := range boards {
		symbols := boards[i].Symbols
		if len(symbols) == 0 {
			continue
		}

		seen := make(map[string]struct{}, len(symbols))
		unique := make([]string, 0, len(symbols))
		for _, code := range symbols {
			if code == "" {
				continue
			}
			if _, dup := seen[code]; dup {
				continue
			}
			seen[code] = struct{}{}
			unique = append(unique, code)
		}
		if len(unique) == len(symbols) {
			continue
		}

		// 换一块新内存，不动 provider 缓存的那份切片
		removed += len(symbols) - len(unique)
		boards[i].Symbols = unique
	}
	return boards, removed
}

// ---------------------------------------------------------------------------
// 辅助函数
// ---------------------------------------------------------------------------

func runWorkers(ctx context.Context, workers, total int, fn func(int)) {
	if total <= 0 {
		return
	}
	if workers > total {
		workers = total
	}
	if workers < 1 {
		workers = 1
	}

	var (
		wg   sync.WaitGroup
		next atomic.Int64
	)
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			// worker 里的 panic 必须兜住：这个 goroutine 不在 handler 调用链上，
			// net/http recover 不到，panic 会直接终止整个进程
			//（表现就是"接口偶发空响应、时好时坏"）。
			defer func() {
				if r := recover(); r != nil {
					slog.Error("worker panic（已兜住）",
						"panic", fmt.Sprint(r), "stack", string(debug.Stack()))
				}
			}()
			for {
				index := int(next.Add(1)) - 1
				if index >= total || ctx.Err() != nil {
					return
				}
				fn(index)
			}
		}()
	}
	wg.Wait()
}

// shiftDate 在 YYYYMMDD 形式的日期上增减自然日。
func shiftDate(date, days int) int {
	parsed, err := time.Parse("20060102", strconv.Itoa(date))
	if err != nil {
		return date
	}
	shifted, err := strconv.Atoi(parsed.AddDate(0, 0, days).Format("20060102"))
	if err != nil {
		return date
	}
	return shifted
}

func normalizeURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		trimmed = "http://" + trimmed
	}
	return strings.TrimRight(trimmed, "/")
}

func sameURL(a, b string) bool {
	return strings.EqualFold(normalizeURL(a), normalizeURL(b))
}

func describeSource(url string) config.DataSource {
	for _, preset := range config.Presets {
		if sameURL(preset.URL, url) {
			return preset
		}
	}
	kind := "custom"
	lower := strings.ToLower(url)
	if strings.Contains(lower, "127.0.0.1") || strings.Contains(lower, "localhost") {
		kind = "local"
	}
	return config.DataSource{Key: "custom", Name: "自定义数据源", URL: url, Kind: kind}
}

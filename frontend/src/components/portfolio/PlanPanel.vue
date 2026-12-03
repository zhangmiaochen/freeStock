<script setup lang="ts">
/**
 * 调仓建议面板：候选池 / 调仓动作 / 持仓·候选对比 三个子表。
 *
 * 数据来自后端 score.BuildRotationPlan，逻辑与参考实现 1:1。
 * 排版重新设计（参考项目是 Qt 的三个表格页签）。
 *
 * 界面上刻意说明了几个容易误解的口径：
 *   - `hold_for_rebound_exit` 是**状态**不是动作
 *   - `keep` 是兜底，不是"评分稳定"的判定
 *   - 只列出**真正配对**的持仓/候选对比（行数 ≤ 换股上限）
 */
import { computed, ref } from "vue";
import { ChartCandlestick, CircleAlert, Info } from "@lucide/vue";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { api, errorMessage } from "@/lib/backend";
import type { PlanReplay, PlanResult, RotationRow, ScoreRow } from "@/lib/backend";
import { trendClass } from "@/lib/format";

const props = defineProps<{ plan: PlanResult }>();
const emit = defineEmits<{ openKline: [code: string]; applied: [] }>();

type Tab = "rotation" | "candidates" | "compare";
const active = ref<Tab>("rotation");

/** 后端已按动作 CASE + rank_no 排好序，这里不再重排 */
const rows = computed<RotationRow[]>(() => props.plan.plan?.rows ?? []);
const candidates = computed<ScoreRow[]>(() =>
  // 参考实现界面是硬编码 head(20)
  (props.plan.candidates ?? []).slice(0, 20),
);
const compare = computed(() => props.plan.plan?.compare ?? []);

/** 按动作统计，用于概览 */
const counts = computed(() => {
  const out: Record<string, number> = {};
  for (const row of rows.value) {
    out[row.action] = (out[row.action] ?? 0) + 1;
  }
  return out;
});

/** 可执行的动作数 */
const executableCount = computed(() => rows.value.filter((row) => row.isExecutable).length);

/**
 * 仓位变化（用户要的是"加几层 / 减几层 / 不动"，不是让他自己对照上一次）。
 *
 * 口径：`targetLayers - currentLayers`。
 *   - current=0, target>0 → 新建
 *   - target=0, current>0 → 清仓
 *   - 其余按正负分成 加仓 / 减仓 / 不动
 */
type LayerKind = "new" | "add" | "reduce" | "clear" | "hold";

const layerKindLabel: Record<LayerKind, string> = {
  new: "新建",
  add: "加仓",
  reduce: "减仓",
  clear: "清仓",
  hold: "不动",
};

function layerChangeOf(row: RotationRow) {
  const current = row.currentLayers ?? 0;
  const target = row.targetLayers ?? current;
  const delta = target - current;
  let kind: LayerKind = "hold";
  if (current === 0 && target > 0) kind = "new";
  else if (target === 0 && current > 0) kind = "clear";
  else if (delta > 0) kind = "add";
  else if (delta < 0) kind = "reduce";
  return { current, target, delta, kind };
}

/** 一句话说清这一行要做什么（层数） */
function layerChangeText(row: RotationRow): string {
  const change = layerChangeOf(row);
  switch (change.kind) {
    case "hold":
      return "不动";
    case "new":
      return `新建 ${change.delta} 层`;
    case "clear":
      return `清仓 ${change.current} 层`;
    case "reduce":
      return `减仓 ${Math.abs(change.delta)} 层`;
    default:
      return `加仓 ${change.delta} 层`;
  }
}

function layerBadgeVariant(kind: LayerKind): "default" | "secondary" | "outline" | "destructive" {
  switch (kind) {
    case "new":
    case "add":
      return "default";
    case "reduce":
      return "secondary";
    case "clear":
      return "destructive";
    default:
      return "outline";
  }
}

/**
 * 组合层面的汇总：总层数变化 + 各类动作几只。
 *
 * 计划表通常只列**要动的**行；持仓里没有对应行的就是"不动"，
 * 这里把它们补进统计，避免用户以为"没列出来的持仓被忽略了"。
 */
const layerSummary = computed(() => {
  const counts: Record<LayerKind, number> = { new: 0, add: 0, reduce: 0, clear: 0, hold: 0 };
  let currentLayers = 0;
  let targetLayers = 0;
  const planned = new Set<string>();
  for (const row of rows.value) {
    const change = layerChangeOf(row);
    counts[change.kind] += 1;
    currentLayers += change.current;
    targetLayers += change.target;
    planned.add(row.tsCode);
  }
  for (const holding of props.plan.holdings ?? []) {
    if (planned.has(holding.tsCode)) continue;
    counts.hold += 1;
    const layers = holding.positionLayers ?? 0;
    currentLayers += layers;
    targetLayers += layers;
  }
  const kinds = (Object.keys(counts) as LayerKind[]).filter((kind) => counts[kind] > 0);
  return {
    counts,
    kinds,
    currentLayers,
    targetLayers,
    delta: targetLayers - currentLayers,
  };
});

// ---- 补做上一次月末调仓 ----
//
// 质量成长只在月末调仓日给目标名单；那天没执行（自动应用被拦、或人不在），
// 隔天开始面板只剩 keep，用户就"没法补"了。后端已有
// ApplyRotationAt(portfolioID, date)，这里把它接出来。
const previewingComplement = ref(false);
const complementPreview = ref<PlanResult | null>(null);
const complementing = ref(false);
const complementMessage = ref("");

const prevDateText = computed(() => {
  const date = props.plan.prevRebalanceDate ?? 0;
  if (!date) return "";
  const s = String(date);
  return `${s.slice(0, 4)}-${s.slice(4, 6)}-${s.slice(6, 8)}`;
});

const canComplement = computed(() => {
  const plan = props.plan;
  if (plan.strategyId !== "quality_growth_pullback") return false;
  if (plan.inRebalanceWindow) return false;
  if (!plan.prevRebalanceDate) return false;
  return (plan.holdings?.length ?? 0) > 0;
});

// ---- 历史建议回放 ----
//
// 月末"该不该清"这类问题，只能看**当天落档的记录**：BuildPlan 会重算，
// 掺入今天的复权因子/股票池/权益，不能当作当天的结论。
const replayOpen = ref(false);
const replayLoading = ref(false);
const replayDates = ref<number[]>([]);
const replayDate = ref<number>(0);
const replay = ref<PlanReplay | null>(null);
const replayError = ref("");

async function toggleReplay() {
  replayOpen.value = !replayOpen.value;
  if (!replayOpen.value || replayDates.value.length > 0) return;
  replayLoading.value = true;
  replayError.value = "";
  try {
    replayDates.value = await api.portfolio.replayDates(props.plan.portfolioId, 60);
    if (replayDates.value.length > 0 && !replayDate.value) {
      replayDate.value = replayDates.value[0];
      await loadReplay();
    }
  } catch (e) {
    replayError.value = errorMessage(e);
  } finally {
    replayLoading.value = false;
  }
}

// ---- 目标名单预览（不受月末窗口限制）----
//
// 月中问"我该不该清仓"时，需要看的是**目标名单**本身，而不是窗口外的 keep。
const targetPreview = ref<PlanResult | null>(null);
const targetLoading = ref(false);

function todayText(): number {
  const now = new Date();
  const mm = String(now.getMonth() + 1).padStart(2, "0");
  const dd = String(now.getDate()).padStart(2, "0");
  return Number(`${now.getFullYear()}${mm}${dd}`);
}

async function loadTargetPreview() {
  if (targetLoading.value) return;
  targetLoading.value = true;
  complementMessage.value = "";
  try {
    targetPreview.value = await api.portfolio.targetListAt(
      props.plan.portfolioId,
      todayText(),
    );
  } catch (e) {
    complementMessage.value = errorMessage(e);
  } finally {
    targetLoading.value = false;
  }
}
async function loadReplay() {
  if (!replayDate.value) return;
  replayLoading.value = true;
  replayError.value = "";
  try {
    replay.value = await api.portfolio.replayPlanAt(props.plan.portfolioId, replayDate.value);
  } catch (e) {
    replayError.value = errorMessage(e);
  } finally {
    replayLoading.value = false;
  }
}

function replayDateText(date: number) {
  const s = String(date);
  return `${s.slice(0, 4)}-${s.slice(4, 6)}-${s.slice(6, 8)}`;
}
async function loadComplementPreview() {
  if (previewingComplement.value) return;
  previewingComplement.value = true;
  complementMessage.value = "";
  try {
    complementPreview.value = await api.portfolio.previewRotationAt(
      props.plan.portfolioId,
      props.plan.prevRebalanceDate ?? 0,
    );
  } catch (e) {
    complementMessage.value = errorMessage(e);
  } finally {
    previewingComplement.value = false;
  }
}

async function doComplement() {
  if (complementing.value) return;
  complementing.value = true;
  complementMessage.value = "";
  try {
    const result = await api.portfolio.applyRotationAt(
      props.plan.portfolioId,
      props.plan.prevRebalanceDate ?? 0,
      complementPreview.value?.fingerprint ?? "",
    );
    complementMessage.value =
      `已按 ${prevDateText.value} 的结论补做：新增 ${result.applied.added} 只、` +
      `减仓 ${result.applied.reduced} 只、清仓 ${result.applied.cleared} 只`;
    emit("applied");
  } catch (e) {
    complementMessage.value = errorMessage(e);
  } finally {
    complementing.value = false;
  }
}
function actionVariant(action: string): "default" | "secondary" | "outline" | "destructive" {
  switch (action) {
    case "clear":
    case "replace_out":
      return "destructive";
    case "add":
    case "add_layer":
    case "replace_in":
      return "default";
    case "reduce":
      return "secondary";
    default:
      return "outline";
  }
}

function fmt(value: number | undefined, digits = 2): string {
  if (value === undefined || value === null || Number.isNaN(value)) return "—";
  return value.toFixed(digits);
}

function fmtSigned(value: number | undefined, digits = 2): string {
  if (value === undefined || value === null || Number.isNaN(value)) return "—";
  return `${value >= 0 ? "+" : ""}${value.toFixed(digits)}`;
}
</script>

<template>
  <section class="bg-card overflow-hidden rounded-lg border">
    <!-- 头部：市场状态 + 参数 + 页签 -->
    <div class="flex flex-wrap items-center gap-2 border-b px-4 py-2">
      <span class="text-sm font-medium">调仓建议</span>
      <Badge
        :variant="plan.marketState.marketState === 'bull' ? 'default'
          : plan.marketState.marketState === 'bear' ? 'destructive' : 'secondary'"
        class="text-[10px]"
      >
        {{ plan.marketState.marketStateLabel }}
      </Badge>
      <span class="text-muted-foreground tabular text-[11px]">
        评分日 {{ plan.strengthDate }} · 建仓线 {{ fmt(plan.config.readyScore, 0) }} ·
        预警 {{ fmt(plan.config.warningScore, 0) }} · 清仓 {{ fmt(plan.config.clearScore, 0) }}
      </span>
      <Badge v-if="executableCount > 0" variant="outline" class="text-[10px]">
        可执行 {{ executableCount }}
      </Badge>

      <div class="ml-auto flex gap-1">
        <Button
          v-for="tab in ([
            { key: 'rotation', label: '调仓动作' },
            { key: 'candidates', label: '候选池' },
            { key: 'compare', label: '持仓·候选对比' },
          ] as const)"
          :key="tab.key"
          size="xs"
          :variant="active === tab.key ? 'default' : 'outline'"
          @click="active = tab.key as Tab"
        >
          {{ tab.label }}
        </Button>
      </div>
    </div>

    <!-- 说明：几个容易误解的地方 -->
    <div v-if="plan.notes?.length" class="text-muted-foreground border-b px-4 py-1.5 text-[11px]">
      <span v-for="(note, index) in plan.notes" :key="index">
        <span v-if="index > 0"> · </span>{{ note }}
      </span>
    </div>

    <!-- ============ 调仓动作 ============ -->
    <div v-if="active === 'rotation'" class="overflow-auto">
      <!-- 月末调仓漏做 → 允许按那一天的数据补做 -->
      <div v-if="canComplement" class="border-b bg-amber-500/10 px-3 py-2 text-[11px]">
        <div class="flex flex-wrap items-center gap-2">
          <CircleAlert class="size-3.5 shrink-0 text-amber-600" />
          <span>
            最近一个月末调仓日 <b>{{ prevDateText }}</b> 已过，当前只显示持仓。
            若那天没执行（或想按那天的结论补做）：
          </span>
          <Button size="xs" variant="outline" :disabled="previewingComplement" @click="loadComplementPreview">
            {{ previewingComplement ? "重算中…" : `按 ${prevDateText} 重算并预览` }}
          </Button>
          <Button size="xs" variant="ghost" :disabled="targetLoading" @click="loadTargetPreview">
            {{ targetLoading ? "计算中…" : "看今天的目标名单（不受月末窗口限制）" }}
          </Button>
        </div>
        <!-- 预览：先看清"按那天的数据"到底要做什么，再决定应用 -->
        <div v-if="complementPreview" class="mt-2 space-y-1.5">
          <p class="text-muted-foreground">
            按 {{ prevDateText }} 的数据重算结果：{{ complementPreview.plan?.rows?.length ?? 0 }} 条动作
            <span v-if="!(complementPreview.plan?.rows?.length)">
              （没有动作）
            </span>
          </p>
          <div v-if="(complementPreview.plan?.rows?.length ?? 0) > 0" class="max-h-40 overflow-auto rounded border">
            <table class="w-full text-[11px]">
              <thead class="bg-muted/40 text-muted-foreground">
                <tr><th class="px-2 py-1 text-left">动作</th><th class="px-2 py-1 text-left">代码</th><th class="px-2 py-1 text-left">名称</th><th class="px-2 py-1 text-right">层数</th></tr>
              </thead>
              <tbody>
                <tr v-for="row in complementPreview.plan?.rows ?? []" :key="row.tsCode" class="border-t">
                  <td class="px-2 py-0.5">{{ row.actionLabel || row.action }}</td>
                  <td class="px-2 py-0.5 font-mono">{{ row.tsCode }}</td>
                  <td class="px-2 py-0.5">{{ row.name }}</td>
                  <td class="px-2 py-0.5 text-right">{{ row.currentLayers }} → {{ row.targetLayers }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <div class="flex items-center gap-2">
            <Button size="xs" variant="destructive" :disabled="complementing" @click="doComplement">
              {{ complementing ? "应用中…" : "确认应用这份预览" }}
            </Button>
            <Button size="xs" variant="ghost" :disabled="complementing" @click="complementPreview = null">
              取消
            </Button>
          </div>
        </div>

        <!-- 今日目标名单：判断"现在该持有什么" -->
        <div v-if="targetPreview" class="mt-2 space-y-1.5">
          <p class="text-muted-foreground">
            按今天的数据算出的目标名单：{{ targetPreview.plan?.rows?.length ?? 0 }} 条动作
            <span v-if="!(targetPreview.plan?.rows?.length)">（目标为空 → 按策略应持币）</span>
            <span v-else>（不是"该清仓"，请按下面的动作看）</span>
          </p>
          <div v-if="(targetPreview.plan?.rows?.length ?? 0) > 0" class="max-h-40 overflow-auto rounded border">
            <table class="w-full text-[11px]">
              <thead class="bg-muted/40 text-muted-foreground">
                <tr><th class="px-2 py-1 text-left">动作</th><th class="px-2 py-1 text-left">代码</th><th class="px-2 py-1 text-left">名称</th><th class="px-2 py-1 text-right">层数</th></tr>
              </thead>
              <tbody>
                <tr v-for="row in targetPreview.plan?.rows ?? []" :key="row.tsCode" class="border-t">
                  <td class="px-2 py-0.5">{{ row.actionLabel || row.action }}</td>
                  <td class="px-2 py-0.5 font-mono">{{ row.tsCode }}</td>
                  <td class="px-2 py-0.5">{{ row.name }}</td>
                  <td class="px-2 py-0.5 text-right">{{ row.currentLayers }} → {{ row.targetLayers }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <Button size="xs" variant="ghost" @click="targetPreview = null">收起</Button>
        </div>
        <p v-if="complementMessage" class="text-muted-foreground mt-1">{{ complementMessage }}</p>
      </div>

      <!-- 历史建议回放：读当天落档的记录，不重算 -->
      <div class="border-b">
        <button
          type="button"
          class="text-muted-foreground hover:text-foreground flex w-full items-center gap-1.5 px-3 py-2 text-[11px]"
          @click="toggleReplay"
        >
          <Info class="size-3" />
          历史建议回放（读当天落档，不重算）
          <span class="ml-auto">{{ replayOpen ? "收起" : "展开" }}</span>
        </button>
        <div v-if="replayOpen" class="space-y-2 px-3 pb-2 text-[11px]">
          <div class="flex flex-wrap items-center gap-2">
            <select
              v-if="replayDates.length"
              v-model.number="replayDate"
              class="bg-background h-7 rounded border px-2"
              @change="loadReplay"
            >
              <option v-for="d in replayDates" :key="d" :value="d">{{ replayDateText(d) }}</option>
            </select>
            <span v-else-if="!replayLoading" class="text-muted-foreground">还没有任何落档记录</span>
            <span v-if="replayLoading" class="text-muted-foreground">读取中…</span>
          </div>
          <p v-if="replayError" class="text-destructive">{{ replayError }}</p>
          <template v-if="replay">
            <p class="text-muted-foreground">
              {{ replayDateText(replay.tradeDate) }}
              <span v-if="replay.strategyLabel"> · {{ replay.strategyLabel }}</span>
              <span v-if="replay.found">
                · 动作 {{ replay.rows.length }} 条（清仓 {{ replay.clearCount }} · 买入
                {{ replay.addCount }} · 持有 {{ replay.keepCount }}）
                <span v-if="replay.healthLabel"> · 健康度 {{ replay.healthLabel }}</span>
              </span>
            </p>
            <p v-if="replay.message" class="text-muted-foreground">{{ replay.message }}</p>
            <div v-if="replay.rows.length" class="max-h-48 overflow-auto rounded border">
              <table class="w-full text-[11px]">
                <thead class="bg-muted/40 text-muted-foreground">
                  <tr>
                    <th class="px-2 py-1 text-left">动作</th>
                    <th class="px-2 py-1 text-left">代码</th>
                    <th class="px-2 py-1 text-left">名称</th>
                    <th class="px-2 py-1 text-right">层数</th>
                    <th class="px-2 py-1 text-left">原因</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="row in replay.rows" :key="row.tsCode" class="border-t">
                    <td class="px-2 py-0.5">{{ row.actionLabel || row.action }}</td>
                    <td class="px-2 py-0.5 font-mono">{{ row.tsCode }}</td>
                    <td class="px-2 py-0.5">{{ row.name }}</td>
                    <td class="px-2 py-0.5 text-right">{{ row.currentLayers }} → {{ row.targetLayers }}</td>
                    <td class="text-muted-foreground px-2 py-0.5">{{ row.reason }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
          </template>
        </div>
      </div>
      <!-- 仓位变化汇总：不用自己对照上一次的持仓 -->
      <div
        v-if="rows.length > 0"
        class="bg-muted/30 flex flex-wrap items-center gap-x-3 gap-y-1 border-b px-3 py-2 text-[11px]"
      >
        <span class="text-muted-foreground">今日仓位</span>
        <span class="tabular font-medium">
          {{ layerSummary.currentLayers }} → {{ layerSummary.targetLayers }} 层
        </span>
        <Badge
          :variant="
            layerSummary.delta > 0 ? 'default' : layerSummary.delta < 0 ? 'secondary' : 'outline'
          "
          class="px-1 py-0 text-[10px]"
        >
          {{ layerSummary.delta > 0 ? `+${layerSummary.delta}` : layerSummary.delta }} 层
        </Badge>
        <span class="text-muted-foreground">·</span>
        <span
          v-for="kind in layerSummary.kinds"
          :key="kind"
          class="text-muted-foreground"
        >
          {{ layerKindLabel[kind] }} {{ layerSummary.counts[kind] }} 只
        </span>
      </div>
      <p v-if="rows.length === 0" class="text-muted-foreground px-4 py-8 text-center text-xs">
        没有调仓动作
      </p>
      <table v-else class="w-full text-xs">
        <thead class="bg-muted/40 text-muted-foreground sticky top-0">
          <tr>
            <th class="px-3 py-2 text-left font-medium">动作</th>
            <th class="px-3 py-2 text-left font-medium">代码</th>
            <th class="px-3 py-2 text-left font-medium">名称</th>
            <th class="px-3 py-2 text-right font-medium">评分</th>
            <th class="px-3 py-2 text-right font-medium">分差</th>
            <th class="px-3 py-2 text-left font-medium">候选</th>
            <th class="px-3 py-2 text-right font-medium">预估提升</th>
            <th class="px-3 py-2 text-left font-medium">仓位变化</th>
            <th class="px-3 py-2 text-left font-medium">执行</th>
            <th class="px-3 py-2 text-left font-medium">原因</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="row in rows"
            :key="`${row.action}-${row.tsCode}-${row.rankNo}`"
            class="hover:bg-muted/30 border-t"
          >
            <td class="px-3 py-1.5">
              <Badge :variant="actionVariant(row.action)" class="px-1 py-0 text-[10px]">
                {{ row.actionPrefix ? `${row.actionPrefix}·` : "" }}{{ row.actionLabel }}
              </Badge>
            </td>
            <td class="tabular px-3 py-1.5 font-mono">{{ row.tsCode }}</td>
            <td class="px-3 py-1.5">{{ row.name || "—" }}</td>
            <td class="tabular px-3 py-1.5 text-right">{{ fmt(row.score) }}</td>
            <td class="tabular px-3 py-1.5 text-right" :class="trendClass(row.scoreGap)">
              {{ row.scoreGap ? fmtSigned(row.scoreGap) : "—" }}
            </td>
            <td class="px-3 py-1.5">
              <span v-if="row.candidateTsCode" class="tabular font-mono">
                {{ row.candidateTsCode }}
              </span>
              <span v-else class="text-muted-foreground">—</span>
            </td>
            <td class="tabular px-3 py-1.5 text-right">
              {{ row.expectedImprovement ? fmtSigned(row.expectedImprovement) : "—" }}
            </td>
            <td class="px-3 py-1.5">
              <Badge
                :variant="layerBadgeVariant(layerChangeOf(row).kind)"
                class="px-1 py-0 text-[10px]"
                :title="`当前 ${row.currentLayers} 层 → 目标 ${row.targetLayers} 层`"
              >
                {{ layerChangeText(row) }}
              </Badge>
              <span
                v-if="row.currentLayers !== row.targetLayers"
                class="text-muted-foreground tabular ml-1"
              >
                {{ row.currentLayers }} → {{ row.targetLayers }}
              </span>
            </td>
            <td class="px-3 py-1.5">
              <Badge v-if="row.isExecutable" variant="outline" class="px-1 py-0 text-[10px]">
                {{ row.requiresConfirmation ? "需确认" : "可应用" }}
              </Badge>
              <span v-else class="text-muted-foreground text-[10px]">仅提醒</span>
            </td>
            <td class="text-muted-foreground px-3 py-1.5">{{ row.reason }}</td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- ============ 候选池 ============ -->
    <div v-else-if="active === 'candidates'" class="overflow-auto">
      <p v-if="candidates.length === 0" class="text-muted-foreground px-4 py-8 text-center text-xs">
        候选池为空（当前市场状态下没有达标的股票）
      </p>
      <table v-else class="w-full text-xs">
        <thead class="bg-muted/40 text-muted-foreground sticky top-0">
          <tr>
            <th class="px-3 py-2 text-left font-medium">代码</th>
            <th class="px-3 py-2 text-left font-medium">名称</th>
            <th class="px-3 py-2 text-right font-medium">总分</th>
            <th class="px-3 py-2 text-right font-medium">趋势</th>
            <th class="px-3 py-2 text-right font-medium">结构</th>
            <th class="px-3 py-2 text-right font-medium">RS</th>
            <th class="px-3 py-2 text-right font-medium">资金</th>
            <th class="px-3 py-2 text-right font-medium">修复</th>
            <th class="px-3 py-2 text-right font-medium">现价</th>
            <th class="px-3 py-2 text-right font-medium">RS20</th>
            <th class="px-3 py-2 text-right font-medium">120日回撤</th>
            <th class="px-3 py-2 text-right font-medium">量比</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="item in candidates" :key="item.tsCode" class="hover:bg-muted/30 border-t">
            <td class="tabular px-3 py-1.5 font-mono">
              <button
                type="button"
                class="hover:underline"
                @click="emit('openKline', item.tsCode)"
              >
                {{ item.tsCode }}
              </button>
            </td>
            <td class="px-3 py-1.5">{{ item.name || "—" }}</td>
            <td class="tabular px-3 py-1.5 text-right font-medium">{{ fmt(item.totalScore) }}</td>
            <td class="tabular px-3 py-1.5 text-right">{{ fmt(item.trendScore, 1) }}</td>
            <td class="tabular px-3 py-1.5 text-right">{{ fmt(item.structureScore, 1) }}</td>
            <td class="tabular px-3 py-1.5 text-right">{{ fmt(item.rsScore, 1) }}</td>
            <td class="tabular px-3 py-1.5 text-right">{{ fmt(item.capitalScore, 1) }}</td>
            <td class="tabular px-3 py-1.5 text-right">{{ fmt(item.repairScore, 1) }}</td>
            <td class="tabular px-3 py-1.5 text-right">{{ fmt(item.closePrice) }}</td>
            <td class="tabular px-3 py-1.5 text-right" :class="trendClass(item.relativeStrength20d)">
              {{ fmtSigned(item.relativeStrength20d) }}
            </td>
            <td class="tabular px-3 py-1.5 text-right" :class="trendClass(item.drawdownFromHigh120)">
              {{ fmt(item.drawdownFromHigh120) }}%
            </td>
            <td class="tabular px-3 py-1.5 text-right">{{ fmt(item.volumeRatio20) }}</td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- ============ 持仓·候选对比 ============ -->
    <div v-else class="overflow-auto">
      <p v-if="compare.length === 0" class="text-muted-foreground px-4 py-8 text-center text-xs">
        没有配对（只有真正配成对的持仓才会写对比，行数不超过换股上限）
      </p>
      <table v-else class="w-full text-xs">
        <thead class="bg-muted/40 text-muted-foreground sticky top-0">
          <tr>
            <th class="px-3 py-2 text-left font-medium">当前持仓</th>
            <th class="px-3 py-2 text-left font-medium">候选替代</th>
            <th class="px-3 py-2 text-right font-medium">总分差</th>
            <th class="px-3 py-2 text-right font-medium">RS 差</th>
            <th class="px-3 py-2 text-right font-medium">修复差</th>
            <th class="px-3 py-2 text-right font-medium">预估提升</th>
            <th class="px-3 py-2 text-left font-medium">主要原因</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="pair in compare"
            :key="pair.holdingTsCode"
            class="hover:bg-muted/30 border-t"
          >
            <td class="px-3 py-1.5">
              <span class="tabular font-mono">{{ pair.holdingTsCode }}</span>
              <span class="text-muted-foreground ml-1">{{ pair.holdingName }}</span>
              <span class="tabular ml-1">{{ fmt(pair.holdingScore) }}</span>
            </td>
            <td class="px-3 py-1.5">
              <span class="tabular font-mono">{{ pair.candidateTsCode }}</span>
              <span class="text-muted-foreground ml-1">{{ pair.candidateName }}</span>
              <span class="tabular ml-1">{{ fmt(pair.candidateScore) }}</span>
            </td>
            <td class="tabular px-3 py-1.5 text-right" :class="trendClass(pair.totalScoreGap)">
              {{ fmtSigned(pair.totalScoreGap) }}
            </td>
            <td class="tabular px-3 py-1.5 text-right" :class="trendClass(pair.rsScoreGap)">
              {{ fmtSigned(pair.rsScoreGap) }}
            </td>
            <td class="tabular px-3 py-1.5 text-right" :class="trendClass(pair.repairScoreGap)">
              {{ fmtSigned(pair.repairScoreGap) }}
            </td>
            <td class="tabular px-3 py-1.5 text-right">
              {{ fmtSigned(pair.expectedPortfolioUplift) }}
            </td>
            <td class="text-muted-foreground px-3 py-1.5">{{ pair.mainReason }}</td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- 口径说明 -->
    <div class="text-muted-foreground flex items-start gap-1.5 border-t px-4 py-2 text-[11px]">
      <Info class="mt-0.5 size-3 shrink-0" />
      <div class="space-y-0.5">
        <p>· <b>继续持有</b>是兜底分支：没命中任何风控条件就归到这里，不代表"评分稳定"</p>
        <p>· 「等待反弹后处理」是<b>状态</b>不是动作，它的动作仍然是「观察」</p>
        <p>· 「减仓」只会在<b>急涨兑现</b>和<b>换股减层</b>两种情形出现</p>
        <p v-if="plan.marketState.days" class="text-amber-500">
          · 市场状态由全市场宽度（80 个交易日）判定，当前取到 {{ plan.marketState.days }} 日
        </p>
      </div>
    </div>

    <div
      v-if="!plan.candidates?.length && counts.replace_in"
      class="text-muted-foreground flex items-center gap-1.5 border-t px-4 py-1.5 text-[11px]"
    >
      <CircleAlert class="size-3" /> 有换入动作但候选池为空，可能是评分刚刷新导致的数据不一致
    </div>
    <div
      v-else-if="!plan.candidates?.length"
      class="text-muted-foreground flex items-center gap-1.5 border-t px-4 py-1.5 text-[11px]"
    >
      <ChartCandlestick class="size-3" /> 候选池为空说明当前市场状态下没有股票达到建仓质量门槛
    </div>
  </section>
</template>

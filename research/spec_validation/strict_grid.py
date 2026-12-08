"""严格口径复现：按规格书字面重跑，未确认项全部做网格而不是预设单值。

规格书写死的：
  R003 股价 ≤ 合理价值才允许买入（不叠加 90% 折扣）
  R005 单股 ≤ 3 层；R006 总 10 层；R007 每层 = 当前账户总资金 10%
  R009 每笔买入独立目标；R010 卖出分批（目标/观察期都是 50%+50%，1–2 天清仓）
  R013–R015 收盘 > 合理价值连续 N 日启动观察期，跌破取消
  5.4 合理 PE 以行业平均 PE 为基础；5.5 预测年度可选（1 年 / 2 年）

规格书没写死、必须由用户确认的（Q001/Q003/Q007）：
  买入条件、波段目标算法、观察期长度 → 全部做网格，报告分布而不是单点

区间：2020-02 ~ 2026-10（申万行业分类只有 2020-01 起，这是"行业 PE 锚"的硬约束）
"""
import itertools
import json
import os

import numpy as np
import pandas as pd

import engine

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")

BASE = dict(start="2020-02-01", end="2026-10-29", capital=1_000_000.0,
            total_layers=10, max_layers_per_stock=3,
            safety=1.0,                 # 规格书：股价 ≤ 合理价值
            layer_mode="dynamic",       # 规格书 8.2：每层 = 当前账户总资金 10%
            require_fair=True, new_signal=True, sell_on_fair=True,
            valuation="ind_y1",
            target_mode="pct", target_pct=0.15, obs_days=2, signal="a")

SIGNALS = [("A 趋势低吸", "a"), ("B 简单回踩", "b"), ("C 60日突破", "c")]
YEARS = [("预测第1年", "ind_y1"), ("预测第2年", "ind_y2")]
TARGETS = [("固定10%", dict(target_mode="pct", target_pct=0.10)),
           ("固定15%", dict(target_mode="pct", target_pct=0.15)),
           ("固定20%", dict(target_mode="pct", target_pct=0.20)),
           ("固定30%", dict(target_mode="pct", target_pct=0.30)),
           ("前高压力位", dict(target_mode="high")),
           ("ATR×6", dict(target_mode="atr", target_atr=6))]
OBS = [("观察1日", 1), ("观察2日", 2)]


def main():
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    dates = P["dates"]
    i0 = int(np.searchsorted(dates.values, np.datetime64(BASE["start"])))
    i1 = int(np.searchsorted(dates.values, np.datetime64(BASE["end"]), side="right")) - 1
    rows = []
    total = len(SIGNALS) * len(YEARS) * len(TARGETS) * len(OBS)
    k = 0
    for (sname, scode), (yname, vmode), (tname, tkw), (oname, od) in itertools.product(
            SIGNALS, YEARS, TARGETS, OBS):
        c = dict(BASE)
        c.update(dict(signal=scode, valuation=vmode, obs_days=od, **tkw))
        res = engine.Sim(P, c).run()
        st = engine.stats(res)
        tr = res["trades"]
        reasons = tr.reason.value_counts(normalize=True).to_dict() if len(tr) else {}
        k += 1
        rows.append({
            "信号": sname, "预测年度": yname, "目标算法": tname, "观察期": oname,
            "年化": round(st["cagr"], 4), "最大回撤": round(st["max_dd"], 4),
            "Sharpe": round(st["sharpe"], 3), "平均仓位": round(st["avg_exposure"], 3),
            "平均层数": round(float(res["layers"].mean()), 2),
            "平均持股": round(float(res["npos"].mean()), 2),
            "买入次数": st.get("n_buys", 0), "批次": st.get("round_trips", 0),
            "胜率": round(st.get("win_rate", 0), 3),
            "平均盈利": round(st.get("avg_win", 0), 3),
            "平均亏损": round(st.get("avg_loss", 0), 3),
            "平均持仓": round(st.get("avg_hold_days", 0), 1),
            "目标卖出占比": round(reasons.get("波段目标", 0) + reasons.get("波段目标-次日", 0), 3),
            "观察期卖出占比": round(reasons.get("合理价值观察期", 0) + reasons.get("合理价值观察期-次日", 0), 3),
        })
        print(f"[{k:3d}/{total}] {sname} {yname} {tname} {oname}  "
              f"CAGR={st['cagr']*100:6.2f}% DD={st['max_dd']*100:6.1f}% "
              f"Sharpe={st['sharpe']:.2f} 买入={st.get('n_buys',0)}", flush=True)

    df = pd.DataFrame(rows)
    df.to_csv(os.path.join(OUT, "strict_grid.csv"), index=False, encoding="utf-8-sig")

    # 同区间的「旧代理口径」对照（自定义：自身历史 PE / 90% 折扣 / 固定层金额）
    c = dict(BASE)
    c.update(dict(valuation="own", safety=0.9, layer_mode="fixed",
                  target_mode="pct", target_pct=0.15, obs_days=2, signal="a"))
    res = engine.Sim(P, c).run()
    st = engine.stats(res)
    tr = res["trades"]
    reasons = tr.reason.value_counts(normalize=True).to_dict() if len(tr) else {}
    old = {"信号": "旧代理(对照)", "预测年度": "—", "目标算法": "固定15%", "观察期": "观察2日",
           "年化": round(st["cagr"], 4), "最大回撤": round(st["max_dd"], 4),
           "Sharpe": round(st["sharpe"], 3), "平均仓位": round(st["avg_exposure"], 3),
           "平均层数": round(float(res["layers"].mean()), 2),
           "平均持股": round(float(res["npos"].mean()), 2),
           "买入次数": st.get("n_buys", 0), "批次": st.get("round_trips", 0),
           "胜率": round(st.get("win_rate", 0), 3),
           "平均盈利": round(st.get("avg_win", 0), 3),
           "平均亏损": round(st.get("avg_loss", 0), 3),
           "平均持仓": round(st.get("avg_hold_days", 0), 1),
           "目标卖出占比": round(reasons.get("波段目标", 0) + reasons.get("波段目标-次日", 0), 3),
           "观察期卖出占比": round(reasons.get("合理价值观察期", 0) + reasons.get("合理价值观察期-次日", 0), 3)}
    df = pd.concat([df, pd.DataFrame([old])], ignore_index=True)
    df.to_csv(os.path.join(OUT, "strict_grid.csv"), index=False, encoding="utf-8-sig")
    print(f"\n旧代理(同区间): CAGR={st['cagr']*100:.2f}% DD={st['max_dd']*100:.1f}%")

    # 基准（同区间）
    C = P["adj_close"]
    seg = C[i0:i1 + 1]
    r = np.diff(seg, axis=0) / seg[:-1]
    r = np.where(np.isfinite(r) & (np.abs(r) < 0.5), r, np.nan)
    ew = pd.Series(np.nanmean(r, axis=1), index=dates[i0 + 1:i1 + 1])
    ew_eq = (1 + ew).cumprod()
    bench = {"ew_cagr": float(ew_eq.iloc[-1] ** (244 / len(ew_eq)) - 1),
             "ew_mdd": float((ew_eq / ew_eq.cummax() - 1).min())}
    try:
        from finalize import load_index
        csi = load_index("000300.SH").reindex(dates[i0:i1 + 1]).ffill().dropna()
        bench["csi_cagr"] = float((csi.iloc[-1] / csi.iloc[0]) ** (244 / len(csi)) - 1)
        bench["csi_mdd"] = float((csi / csi.cummax() - 1).min())
    except Exception as e:
        bench["csi_error"] = str(e)
    with open(os.path.join(OUT, "strict_benchmark.json"), "w", encoding="utf-8") as f:
        json.dump(bench, f, ensure_ascii=False, indent=2)

    print("\n=== 分布 ===")
    print(df[["年化", "最大回撤", "Sharpe"]].describe(percentiles=[.1, .5, .9]).round(3).to_string())
    print("跑赢沪深300 的组合占比: %.1f%%" % (100 * (df["年化"] > bench.get("csi_cagr", 0)).mean()))
    print("正收益组合占比: %.1f%%" % (100 * (df["年化"] > 0).mean()))
    print("基准:", bench)


if __name__ == "__main__":
    main()

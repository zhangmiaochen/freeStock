"""交易者视角的四段验证，对比三种"合理价值"锚。

锚：
  ind  —— 行业当下 PE 中位数（市场情绪）
  norm —— 行业 PE 的 36 个月中位数（跨周期判断，交易者口径）
  own  —— 个股自身 3 年 PE 中位数
"""
import json
import os

import numpy as np
import pandas as pd

import engine

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")
START, END = "2020-02-01", "2026-10-29"
ANCHORS = {"行业当下PE": ("ind_y1", "fair_cap_ind_y1"),
           "行业3年中位": ("norm_y1", "fair_cap_norm_y1"),
           "自身历史PE": ("own", "fair_cap")}


def month_ends(dates, start, end):
    s = pd.Series(dates)
    idx = s[(s >= pd.Timestamp(start)) & (s <= pd.Timestamp(end))]
    me = idx.groupby([idx.dt.year, idx.dt.month]).last()
    return [dates.get_loc(d) for d in me.values]


def fwd(C, i, h):
    if i + h >= C.shape[0]:
        return np.full(C.shape[1], np.nan)
    a, b = C[i], C[i + h]
    with np.errstate(invalid="ignore", divide="ignore"):
        r = b / a - 1
    r[~np.isfinite(r)] = np.nan
    return r


def d1(P, key):
    dates, C = P["dates"], P["adj_close"]
    MC, U, FC = P["mcap"], P["universe"], P[key]
    q_ret = {k: [] for k in range(1, 6)}
    ics = []
    for i in month_ends(dates, START, END):
        m = U[i] & np.isfinite(FC[i]) & (FC[i] > 0) & (MC[i] > 0)
        idx = np.flatnonzero(m)
        if len(idx) < 300:
            continue
        margin = FC[i, idx] / MC[i, idx]
        r6 = fwd(C, i, 126)[idx]
        ok = np.isfinite(margin) & np.isfinite(r6)
        if ok.sum() < 300:
            continue
        q = pd.qcut(pd.Series(margin[ok]), 5, labels=False, duplicates="drop") + 1
        for k in range(1, 6):
            sel = (q == k).values
            q_ret[k].append(np.nanmean(r6[ok][sel]))
        ics.append(pd.Series(margin[ok]).corr(pd.Series(r6[ok]), method="spearman"))
    return {"r6": {k: float(np.nanmean(v)) for k, v in q_ret.items()},
            "ic": float(np.nanmean(ics)), "ic_pos": float(np.mean(np.array(ics) > 0)),
            "months": len(ics)}


def d2d5(P, key):
    dates, C = P["dates"], P["adj_close"]
    MC, U, FC, SIG = P["mcap"], P["universe"], P[key], P["sig_a"]
    i0 = int(np.searchsorted(dates.values, np.datetime64(START)))
    i1 = int(np.searchsorted(dates.values, np.datetime64(END), side="right")) - 1
    hold_s, hold_n, hit_s, hit_n = [], [], [], []
    for i in range(i0, i1 - 63, 5):
        m = U[i] & np.isfinite(FC[i]) & (FC[i] > 0) & (MC[i] > 0)
        if m.sum() < 300:
            continue
        margin = np.where(m, FC[i] / MC[i], -np.inf)
        thr = np.nanpercentile(margin[m], 80)
        cheap = m & (margin >= thr)
        r = fwd(C, i, 63)
        s, ns = cheap & SIG[i], cheap & ~SIG[i]
        ok = cheap & np.isfinite(r)
        if (ok & SIG[i]).sum() and (ok & ~SIG[i]).sum() > 20:
            hold_s.append(np.nanmean(r[ok & SIG[i]]))
            hold_n.append(np.nanmean(r[ok & ~SIG[i]]))
        p0 = C[i + 1]
        path = C[i + 2:i + 2 + 60]
        with np.errstate(invalid="ignore", divide="ignore"):
            rel = path / p0 - 1
        hit = np.nansum(rel >= 0.10, axis=0) > 0
        ss = s & np.isfinite(C[i + 1])
        nn = ns & np.isfinite(C[i + 1])
        if ss.sum():
            hit_s.append(np.mean(hit[ss]))
        if nn.sum() > 20:
            hit_n.append(np.mean(hit[nn]))
    return {"hold_sig": float(np.mean(hold_s)), "hold_nosig": float(np.mean(hold_n)),
            "hit_sig": float(np.mean(hit_s)), "hit_nosig": float(np.mean(hit_n)),
            "days": len(hold_n)}


def run_sys(P, vmode):
    c = dict(start=START, end=END, capital=1e6, total_layers=10, max_layers_per_stock=3,
             safety=1.0, layer_mode="dynamic", require_fair=True, new_signal=True,
             sell_on_fair=True, valuation=vmode, signal="a", target_mode="high", obs_days=2)
    r = engine.Sim(P, c).run()
    s = engine.stats(r)
    b = r["buys"]
    return {"cagr": s["cagr"], "mdd": s["max_dd"], "sharpe": s["sharpe"],
            "buys": int(len(b)), "layer2": int((b["layer"] == 2).sum()),
            "exposure": s["avg_exposure"]}


def main():
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    out = {}
    for name, (vmode, key) in ANCHORS.items():
        out[name] = {"d1": d1(P, key), "d2d5": d2d5(P, key), "sys": run_sys(P, vmode)}
        print(f"\n== {name} ==")
        print("  D1 未来6月分组(Q1贵→Q5便宜):", {k: f"{v*100:.1f}%" for k, v in out[name]["d1"]["r6"].items()},
              " IC", round(out[name]["d1"]["ic"], 4))
        d = out[name]["d2d5"]
        print(f"  D2 便宜组3月持有: 信号 {d['hold_sig']*100:.1f}% vs 无信号 {d['hold_nosig']*100:.1f}%")
        print(f"  D5 60日摸+10%: 信号 {d['hit_sig']:.1%} vs 无信号 {d['hit_nosig']:.1%}")
        s = out[name]["sys"]
        print(f"  组合: CAGR {s['cagr']*100:.2f}% DD {s['mdd']*100:.1f}% Sharpe {s['sharpe']:.2f} "
              f"买入 {s['buys']} 二层 {s['layer2']} 仓位 {s['exposure']*100:.0f}%")
    with open(os.path.join(OUT, "trader_view.json"), "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, indent=2, default=float)


if __name__ == "__main__":
    main()

"""按交易者的决策链验证：估值、买点、加层、卖出。

D1 估值：每月横截面按安全边际分 5 组，看未来 6/12 个月收益（月度等权，避免跨期混池）
D2 买点：逐日取"便宜组"（安全边际前 20%），比较有/无技术信号的未来 3 个月收益
D3 加层：持仓期间第二层机会的频率
D4 卖出：逐笔对照"实际卖出 vs 持有 60/120/252 日"
"""
import json
import os

import numpy as np
import pandas as pd

import engine

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")


def month_ends(dates, start, end):
    s = pd.Series(dates)
    idx = s[(s >= pd.Timestamp(start)) & (s <= pd.Timestamp(end))]
    me = idx.groupby([idx.dt.year, idx.dt.month]).last()
    return [dates.get_loc(d) for d in me.values]


def forward(C, i, h):
    if i + h >= C.shape[0]:
        return np.full(C.shape[1], np.nan)
    a, b = C[i], C[i + h]
    with np.errstate(invalid="ignore", divide="ignore"):
        r = b / a - 1
    r[~np.isfinite(r)] = np.nan
    return r


def d1_value(P, start="2020-02-01", end="2026-10-29"):
    dates, C = P["dates"], P["adj_close"]
    MC, U = P["mcap"], P["universe"]
    anchors = {"行业PE": P["fair_cap_ind_y1"], "自身历史PE": P["fair_cap"]}
    out = {}
    for aname, FC in anchors.items():
        rows6 = {k: [] for k in range(1, 6)}
        rows12 = {k: [] for k in range(1, 6)}
        ics = []
        for i in month_ends(dates, start, end):
            m = U[i] & np.isfinite(FC[i]) & (FC[i] > 0) & (MC[i] > 0)
            idx = np.flatnonzero(m)
            if len(idx) < 300:
                continue
            margin = FC[i, idx] / MC[i, idx]
            r6 = forward(C, i, 126)[idx]
            r12 = forward(C, i, 252)[idx]
            ok = np.isfinite(margin) & np.isfinite(r6)
            if ok.sum() < 300:
                continue
            q = pd.qcut(pd.Series(margin[ok]), 5, labels=False, duplicates="drop") + 1
            for k in range(1, 6):
                sel = (q == k).values
                rows6[k].append(np.nanmean(r6[ok][sel]))
                if np.isfinite(r12[ok][sel]).any():
                    rows12[k].append(np.nanmean(r12[ok][sel]))
            ics.append(pd.Series(margin[ok]).corr(pd.Series(r6[ok]), method="spearman"))
        out[aname] = {
            "r6": {k: float(np.nanmean(v)) for k, v in rows6.items()},
            "r12": {k: float(np.nanmean(v)) for k, v in rows12.items()},
            "ic_mean": float(np.nanmean(ics)),
            "ic_positive": float(np.mean(np.array(ics) > 0)),
            "months": len(ics),
        }
    return out


def d2_timing(P, start="2020-02-01", end="2026-10-29", step=5):
    """逐日：便宜组（安全边际前 20%）里，有信号 vs 无信号的未来 63 日收益。"""
    dates, C = P["dates"], P["adj_close"]
    MC, U, FC = P["mcap"], P["universe"], P["fair_cap_ind_y1"]
    SIG = P["sig_a"]
    i0 = int(np.searchsorted(dates.values, np.datetime64(start)))
    i1 = int(np.searchsorted(dates.values, np.datetime64(end), side="right")) - 1
    sig_r, nosig_r = [], []
    for i in range(i0, i1 - 63, step):
        m = U[i] & np.isfinite(FC[i]) & (FC[i] > 0) & (MC[i] > 0)
        if m.sum() < 300:
            continue
        margin = np.where(m, FC[i] / MC[i], -np.inf)
        thr = np.nanpercentile(margin[m], 80)
        cheap = m & (margin >= thr)
        r = forward(C, i, 63)
        ok = cheap & np.isfinite(r)
        if ok.sum() < 50:
            continue
        s = ok & SIG[i]
        ns = ok & ~SIG[i]
        if s.sum():
            sig_r.append(np.nanmean(r[s]))
        if ns.sum() > 20:
            nosig_r.append(np.nanmean(r[ns]))
    return {"days": len(nosig_r), "signal_days_avg_n": float(np.mean([1]) if not sig_r else 1),
            "sig_ret3m": float(np.mean(sig_r)) if sig_r else None,
            "nosig_ret3m": float(np.mean(nosig_r)) if nosig_r else None,
            "excess": float(np.mean(sig_r) - np.mean(nosig_r)) if sig_r and nosig_r else None}


def run_base(P, start="2020-02-01", end="2026-10-29"):
    c = dict(capital=1e6, total_layers=10, max_layers_per_stock=3, safety=1.0,
             layer_mode="dynamic", require_fair=True, new_signal=True, sell_on_fair=True,
             valuation="ind_y1", signal="a", target_mode="high", obs_days=2,
             start=start, end=end)
    return engine.Sim(P, c).run()


def d3_layers(res):
    b = res["buys"]
    return {"buys": int(len(b)), "layer1": int((b["layer"] == 1).sum()),
            "layer2": int((b["layer"] == 2).sum()), "layer3": int((b["layer"] == 3).sum())}


def d4_exit(P, res):
    b, tr = res["buys"], res["trades"]
    C = P["adj_close"]
    dates, syms = P["dates"], P["symbols"]
    dpos = {d: i for i, d in enumerate(dates)}
    rows = []
    for row in b.itertuples():
        i = dpos.get(pd.Timestamp(row.date))
        if i is None:
            continue
        j = syms.get_loc(row.symbol)
        p0 = row.price
        def ret_at(h):
            if i + h >= len(dates):
                return np.nan
            p = C[i + h, j]
            return p / p0 - 1 if np.isfinite(p) else np.nan
        seg = C[i + 1:i + 61, j]
        seg = seg[np.isfinite(seg)]
        rows.append({"date": row.date, "symbol": row.symbol,
                     "hold60": ret_at(60), "hold120": ret_at(120), "hold252": ret_at(252),
                     "max60": float(seg.max() / p0 - 1) if len(seg) else np.nan})
    df = pd.DataFrame(rows)
    # 逐笔实际收益 = 按股数加权的成交收益
    act = tr.assign(w=tr.qty).groupby(["symbol", "buy_date"]).apply(
        lambda x: np.average(x["ret"], weights=x["w"]), include_groups=False).rename("actual")
    df = df.merge(act, left_on=["symbol", "date"], right_index=True, how="left")
    out = {"n": int(len(df)),
           "actual": float(df["actual"].mean()),
           "hold60": float(df["hold60"].mean()),
           "hold120": float(df["hold120"].mean()),
           "hold252": float(df["hold252"].mean()),
           "max60": float(df["max60"].mean()),
           "actual_win": float((df["actual"] > 0).mean()),
           "hold252_win": float((df["hold252"] > 0).mean())}
    return out, df


def main():
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    res = run_base(P)
    d1 = d1_value(P)
    d2 = d2_timing(P)
    d3 = d3_layers(res)
    d4, df4 = d4_exit(P, res)
    out = {"d1": d1, "d2": d2, "d3": d3, "d4": d4}
    with open(os.path.join(OUT, "edge_test.json"), "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, indent=2, default=float)
    df4.to_csv(os.path.join(OUT, "edge_exit_detail.csv"), index=False, encoding="utf-8-sig")

    print("=== D1 估值分组（月度等权，未来6个月）===")
    for k, v in d1.items():
        print(f"{k}: IC={v['ic_mean']:.4f} IC>0={v['ic_positive']:.0%} months={v['months']}")
        print("  r6 by quintile(Q1贵→Q5便宜):", {q: f"{x*100:.1f}%" for q, x in v["r6"].items()})
        print("  r12:", {q: f"{x*100:.1f}%" for q, x in v["r12"].items()})
    print("\n=== D2 买点增量 ===", json.dumps({k: (round(v, 4) if isinstance(v, float) else v)
                                           for k, v in d2.items()}, ensure_ascii=False))
    print("=== D3 加层 ===", json.dumps(d3, ensure_ascii=False))
    print("=== D4 卖出 ===", json.dumps({k: (round(v, 4) if isinstance(v, float) else v)
                                      for k, v in d4.items()}, ensure_ascii=False))


if __name__ == "__main__":
    main()

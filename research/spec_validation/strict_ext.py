"""严格口径的扩展区间检验：2013-2026（行业分类用 2020-01 快照回填，存在分类前视）。

只跑「趋势低吸」信号（系统自带的买点）的 24 种组合，检验 2020-2026 的结论是否只在短窗口成立。
"""
import itertools
import json
import os

import numpy as np
import pandas as pd

import engine

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")

BASE = dict(start="2013-01-01", end="2026-10-29", capital=1_000_000.0,
            total_layers=10, max_layers_per_stock=3, safety=1.0,
            layer_mode="dynamic", require_fair=True, new_signal=True,
            sell_on_fair=True, valuation="ind_y1",
            target_mode="pct", target_pct=0.15, obs_days=2, signal="a")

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
    rows = []
    for (yname, vmode), (tname, tkw), (oname, od) in itertools.product(YEARS, TARGETS, OBS):
        c = dict(BASE)
        c.update(dict(valuation=vmode, obs_days=od, **tkw))
        res = engine.Sim(P, c).run()
        st = engine.stats(res)
        rows.append({"预测年度": yname, "目标算法": tname, "观察期": oname,
                     "年化": round(st["cagr"], 4), "最大回撤": round(st["max_dd"], 4),
                     "Sharpe": round(st["sharpe"], 3),
                     "平均仓位": round(st["avg_exposure"], 3),
                     "买入次数": st.get("n_buys", 0), "批次": st.get("round_trips", 0),
                     "胜率": round(st.get("win_rate", 0), 3),
                     "平均持仓": round(st.get("avg_hold_days", 0), 1)})
        print(f"{yname} {tname} {oname}: CAGR={st['cagr']*100:6.2f}% "
              f"DD={st['max_dd']*100:6.1f}% Sharpe={st['sharpe']:.2f}", flush=True)
    df = pd.DataFrame(rows)
    df.to_csv(os.path.join(OUT, "strict_ext_2013.csv"), index=False, encoding="utf-8-sig")

    i0 = int(np.searchsorted(dates.values, np.datetime64(BASE["start"])))
    i1 = int(np.searchsorted(dates.values, np.datetime64(BASE["end"]), side="right")) - 1
    seg = P["adj_close"][i0:i1 + 1]
    r = np.diff(seg, axis=0) / seg[:-1]
    r = np.where(np.isfinite(r) & (np.abs(r) < 0.5), r, np.nan)
    ew = (1 + pd.Series(np.nanmean(r, axis=1))).cumprod()
    bench = {"ew_cagr": float(ew.iloc[-1] ** (244 / len(ew)) - 1),
             "ew_mdd": float((ew / ew.cummax() - 1).min())}
    from finalize import load_index
    csi = load_index("000300.SH").reindex(dates[i0:i1 + 1]).ffill().dropna()
    bench["csi_cagr"] = float((csi.iloc[-1] / csi.iloc[0]) ** (244 / len(csi)) - 1)
    bench["csi_mdd"] = float((csi / csi.cummax() - 1).min())
    with open(os.path.join(OUT, "strict_ext_benchmark.json"), "w", encoding="utf-8") as f:
        json.dump(bench, f, ensure_ascii=False, indent=2)
    print(df[["年化", "最大回撤", "Sharpe"]].describe(percentiles=[.1, .5, .9]).round(3).to_string())
    print("bench:", bench)


if __name__ == "__main__":
    main()

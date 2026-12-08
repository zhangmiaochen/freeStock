"""严格口径代表组合的诊断：退出原因、层级、年度、卖飞。"""
import json
import os

import numpy as np
import pandas as pd

import engine

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")

BASE = dict(start="2020-02-01", end="2026-10-29", capital=1_000_000.0,
            total_layers=10, max_layers_per_stock=3, safety=1.0,
            layer_mode="dynamic", require_fair=True, new_signal=True,
            sell_on_fair=True, valuation="ind_y1", signal="a")


def diag(P, c, name):
    res = engine.Sim(P, c).run()
    st = engine.stats(res)
    tr = res["trades"]
    dates, syms = P["dates"], P["symbols"]
    dpos = {d: i for i, d in enumerate(dates)}
    out = {"name": name, "cagr": st["cagr"], "mdd": st["max_dd"], "sharpe": st["sharpe"],
           "exposure": st["avg_exposure"], "buys": st.get("n_buys", 0),
           "layers_mean": float(res["layers"].mean()), "stocks_mean": float(res["npos"].mean())}
    g = tr.groupby("reason").agg(n=("ret", "size"), avg=("ret", "mean"), win=("ret", lambda x: (x > 0).mean()))
    out["exit"] = {k: {"n": int(v["n"]), "avg": float(v["avg"]), "win": float(v["win"])} for k, v in g.iterrows()}
    buys = res["buys"]
    out["layer_dist"] = {int(k): int(v) for k, v in buys["layer"].value_counts().sort_index().items()}
    eq = res["equity"]
    ann = (eq.resample("YE").last() / eq.resample("YE").first() - 1)
    out["yearly"] = {int(k.year): float(v) for k, v in ann.items()}
    # 卖飞
    last = tr.sort_values("date").groupby("symbol").tail(1)
    c20, c60 = [], []
    for row in last.itertuples():
        i = dpos.get(pd.Timestamp(row.date))
        if i is None:
            continue
        j = syms.get_loc(row.symbol)
        for arr, h in ((c20, 20), (c60, 60)):
            f = P["adj_close"][i + 1:i + 1 + h, j]
            f = f[np.isfinite(f)]
            if len(f):
                arr.append(float(f.max() / row.price - 1))
    out["sell_then_20d"] = float(np.nanmean(c20)) if c20 else None
    out["sell_then_60d"] = float(np.nanmean(c60)) if c60 else None
    out["sell_then_up20_60d"] = float(np.mean(np.array(c60) > 0.2)) if c60 else None
    return out, res


def main():
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    cases = [
        ("A + 第1年 + ATR×6 + 观察1日", dict(target_mode="atr", target_atr=6, obs_days=1)),
        ("A + 第1年 + 固定15% + 观察2日", dict(target_mode="pct", target_pct=0.15, obs_days=2)),
    ]
    res_all = {}
    for name, kw in cases:
        c = dict(BASE)
        c.update(kw)
        out, res = diag(P, c, name)
        res_all[name] = out
        print(f"\n=== {name} ===")
        print(f"CAGR={out['cagr']*100:.2f}% DD={out['mdd']*100:.1f}% Sharpe={out['sharpe']:.2f} "
              f"仓位={out['exposure']:.2f} 层={out['layers_mean']:.2f} 股={out['stocks_mean']:.2f} 买入={out['buys']}")
        print("退出:", json.dumps(out["exit"], ensure_ascii=False, indent=1))
        print("层级:", out["layer_dist"])
        print("年度:", {k: round(v * 100, 1) for k, v in out["yearly"].items()})
        print(f"卖飞: 20d {out['sell_then_20d']*100:.1f}% 60d {out['sell_then_60d']*100:.1f}% "
              f">20%@60d {out['sell_then_up20_60d']*100:.0f}%")
        res["trades"].to_csv(os.path.join(OUT, f"strict_trades_{len(res_all)}.csv"),
                             index=False, encoding="utf-8-sig")
    with open(os.path.join(OUT, "strict_diag.json"), "w", encoding="utf-8") as f:
        json.dump(res_all, f, ensure_ascii=False, indent=2)


if __name__ == "__main__":
    main()

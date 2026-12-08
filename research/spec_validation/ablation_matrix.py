"""规则归因：在固定买点（趋势低吸）、固定观察期（2日）、固定预测年度（第1年）下，
对 6 种目标算法各跑 8 个规则变体，报告"相对基准的中位变化"，避免单点结论。

输出 results/ablation_matrix.csv
"""
import os

import numpy as np
import pandas as pd

import engine

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")

BASE = dict(start="2020-02-01", end="2026-10-29", capital=1_000_000.0,
            total_layers=10, max_layers_per_stock=3, safety=1.0,
            layer_mode="dynamic", require_fair=True, new_signal=True,
            sell_on_fair=True, valuation="ind_y1", signal="a",
            target_mode="pct", target_pct=0.15, obs_days=2)

TARGETS = [("固定10%", dict(target_mode="pct", target_pct=0.10)),
           ("固定15%", dict(target_mode="pct", target_pct=0.15)),
           ("固定20%", dict(target_mode="pct", target_pct=0.20)),
           ("固定30%", dict(target_mode="pct", target_pct=0.30)),
           ("前高", dict(target_mode="high")),
           ("ATR6", dict(target_mode="atr", target_atr=6))]

VARIANTS = [
    ("基准（规格书）", {}),
    ("去掉估值硬约束", {"require_fair": False}),
    ("跌8%补仓/无新信号", {"new_signal": False, "avg_down": 0.08}),
    ("-15%止损（规格外）", {"stop_loss": 0.15}),
    ("取消单股3层上限", {"max_layers_per_stock": 10}),
    ("买入≤0.9×合理价值", {"safety": 0.9}),
    ("固定10万/层", {"layer_mode": "fixed"}),
    ("关闭观察期", {"sell_on_fair": False}),
]


def main():
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    rows = []
    for vname, vkw in VARIANTS:
        for tname, tkw in TARGETS:
            c = dict(BASE)
            c.update(tkw)
            c.update(vkw)
            r = engine.Sim(P, c).run()
            s = engine.stats(r)
            rows.append({"变体": vname, "目标": tname, "年化": s["cagr"],
                         "回撤": s["max_dd"], "Sharpe": s["sharpe"],
                         "买入": s.get("n_buys", 0)})
        print(f"{vname} done", flush=True)
    df = pd.DataFrame(rows)
    df.to_csv(os.path.join(OUT, "ablation_matrix.csv"), index=False, encoding="utf-8-sig")

    base = df[df["变体"] == "基准（规格书）"].set_index("目标")["年化"]
    print("\n各变体相对基准的中位变化（6 种目标）:")
    for v in df["变体"].unique():
        sub = df[df["变体"] == v].set_index("目标")["年化"]
        d = (sub - base).median()
        print(f"  {v:18s} Δ年化 {d*100:+.2f}pp   年化中位 {sub.median()*100:5.2f}%  回撤中位 {df[df['变体']==v]['回撤'].median()*100:6.1f}%")


if __name__ == "__main__":
    main()

"""严格口径图表：72 组年化分布 + 代表组合净值。"""
import os

import numpy as np
import pandas as pd

import engine
from finalize import load_index

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")
BASE = dict(start="2020-02-01", end="2026-10-29", capital=1_000_000.0,
            total_layers=10, max_layers_per_stock=3, safety=1.0,
            layer_mode="dynamic", require_fair=True, new_signal=True,
            sell_on_fair=True, valuation="ind_y1", signal="a")


def main():
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
    plt.rcParams["font.sans-serif"] = ["Microsoft YaHei", "SimHei", "DejaVu Sans"]
    plt.rcParams["axes.unicode_minus"] = False

    g = pd.read_csv(os.path.join(OUT, "strict_grid.csv"))
    g = g[g["信号"] != "旧代理(对照)"]
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    dates = P["dates"]
    i0 = int(np.searchsorted(dates.values, np.datetime64(BASE["start"])))
    i1 = int(np.searchsorted(dates.values, np.datetime64(BASE["end"]), side="right")) - 1

    # 全 A 等权：月度再平衡（可投资口径），不是日度再平衡
    px = pd.DataFrame(P["adj_close"][i0:i1 + 1], index=dates[i0:i1 + 1])
    me = px.resample("ME").last()
    mret = me.pct_change(fill_method=None).where(lambda x: x.abs() < 0.8)
    ew_m = mret.mean(axis=1).dropna()
    ew_eq = (1 + ew_m).cumprod()
    ew_cagr = float(ew_eq.iloc[-1] ** (12 / len(ew_eq)) - 1)
    ew_dd = float((ew_eq / ew_eq.cummax() - 1).min())

    # 图1：分布
    fig, ax = plt.subplots(figsize=(10, 4.6))
    ax.hist(g["年化"] * 100, bins=18, color="tab:blue", alpha=0.65, edgecolor="white")
    ax.axvline(g["年化"].median() * 100, color="black", lw=1.6, label=f"72 组中位 {g['年化'].median()*100:.1f}%")
    ax.axvline(ew_cagr * 100, color="tab:green", lw=1.6, ls="--", label=f"全A等权(月度) {ew_cagr*100:.1f}%")
    ax.axvline(1.37, color="tab:orange", lw=1.6, ls="--", label="沪深300 1.4%")
    ax.set_xlabel("年化收益 %（2020-02 ~ 2026-10）")
    ax.set_ylabel("组合数")
    ax.set_title("严格口径：未确认参数（买点/目标/观察期/预测年度）的 72 种组合")
    ax.legend(fontsize=9)
    ax.grid(alpha=0.3, axis="y")
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "strict_dist.png"), dpi=130)
    plt.close(fig)

    # 图2：代表组合净值
    cases = [("A + ATR×6 + 观察1日", dict(target_mode="atr", target_atr=6, obs_days=1)),
             ("A + 固定15% + 观察2日", dict(target_mode="pct", target_pct=0.15, obs_days=2))]
    fig, ax = plt.subplots(figsize=(10.5, 4.8))
    for name, kw in cases:
        c = dict(BASE)
        c.update(kw)
        res = engine.Sim(P, c).run()
        eq = res["equity"]
        ax.plot(eq.index, eq / eq.iloc[0], lw=1.5, label=name)
    csi = load_index("000300.SH").reindex(dates[i0:i1 + 1]).ffill().dropna()
    ax.plot(csi.index, csi / csi.iloc[0], lw=1.0, color="tab:orange", ls="--", label="沪深300")
    ax.plot(ew_eq.index, ew_eq, lw=1.2, color="tab:green", ls=":", label="全A等权（月度再平衡）")
    ax.set_title("严格口径代表组合净值（2020-02 ~ 2026-10，初始 100 万）")
    ax.set_ylabel("净值")
    ax.legend(fontsize=9)
    ax.grid(alpha=0.3)
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "strict_equity.png"), dpi=130)
    plt.close(fig)
    print("saved")


if __name__ == "__main__":
    main()

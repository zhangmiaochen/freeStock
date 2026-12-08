"""v3 图表：趋势低吸买点的 24 格条件分布 + 中位净值。"""
import itertools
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
            sell_on_fair=True, valuation="ind_y1", signal="a",
            target_mode="pct", target_pct=0.15, obs_days=2)
TARGETS = [("10%", dict(target_mode="pct", target_pct=0.10)),
           ("15%", dict(target_mode="pct", target_pct=0.15)),
           ("20%", dict(target_mode="pct", target_pct=0.20)),
           ("30%", dict(target_mode="pct", target_pct=0.30)),
           ("前高", dict(target_mode="high")),
           ("ATR6", dict(target_mode="atr", target_atr=6))]


def main():
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
    plt.rcParams["font.sans-serif"] = ["Microsoft YaHei", "SimHei", "DejaVu Sans"]
    plt.rcParams["axes.unicode_minus"] = False

    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    dates = P["dates"]
    i0 = int(np.searchsorted(dates.values, np.datetime64(BASE["start"])))
    i1 = int(np.searchsorted(dates.values, np.datetime64(BASE["end"]), side="right")) - 1

    rows, curves = [], []
    for (tname, tkw), fy, obs in itertools.product(TARGETS, ["ind_y1", "ind_y2"], [1, 2]):
        c = dict(BASE)
        c.update(tkw)
        c["valuation"] = fy
        c["obs_days"] = obs
        r = engine.Sim(P, c).run()
        s = engine.stats(r)
        rows.append({"目标": tname, "年度": "第1年" if fy.endswith("y1") else "第2年",
                     "观察期": obs, "年化": s["cagr"], "回撤": s["max_dd"]})
        curves.append(r["equity"])
    df = pd.DataFrame(rows).sort_values("年化")
    df.to_csv(os.path.join(OUT, "v3_cells.csv"), index=False, encoding="utf-8-sig")

    # 图1：24 格年化
    fig, ax = plt.subplots(figsize=(11, 4.4))
    x = np.arange(len(df))
    ax.bar(x, df["年化"] * 100, color="tab:blue", alpha=0.7)
    ax.axhline(df["年化"].median() * 100, color="black", lw=1.4,
               label=f"24 格中位 {df['年化'].median()*100:.1f}%")
    ax.axhline(4.62, color="tab:green", lw=1.4, ls="--", label="全A等权(月度) 4.6%")
    ax.axhline(1.37, color="tab:orange", lw=1.4, ls="--", label="沪深300 1.4%")
    ax.set_xticks(x)
    ax.set_xticklabels([f"{r.目标}\n{r.年度}{r.观察期}日" for r in df.itertuples()], fontsize=7)
    ax.set_ylabel("年化 %")
    ax.set_title("严格口径：趋势低吸买点 × 6 目标 × 2 预测年度 × 2 观察期（2020-02 ~ 2026-10）")
    ax.legend(fontsize=8)
    ax.grid(alpha=0.3, axis="y")
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "v3_cells.png"), dpi=130)
    plt.close(fig)

    # 图2：24 格中位净值 vs 基准
    E = pd.DataFrame({i: e for i, e in enumerate(curves)})
    med = E.median(axis=1)
    csi = load_index("000300.SH").reindex(dates[i0:i1 + 1]).ffill().dropna()
    px = pd.DataFrame(P["adj_close"][i0:i1 + 1], index=dates[i0:i1 + 1])
    me = px.resample("ME").last()
    mret = me.pct_change(fill_method=None).where(lambda x: x.abs() < 0.8)
    ew = (1 + mret.mean(axis=1).dropna()).cumprod()

    fig, ax = plt.subplots(figsize=(10.5, 4.6))
    ax.plot(med.index, med / med.iloc[0], lw=1.8, label="24 格中位净值")
    ax.plot(csi.index, csi / csi.iloc[0], lw=1.1, ls="--", color="tab:orange", label="沪深300")
    ax.plot(ew.index, ew, lw=1.1, ls=":", color="tab:green", label="全A等权（月度再平衡）")
    ax.set_title("严格口径：24 种未定参数组合的中位净值（2020-02 ~ 2026-10，初始 100 万）")
    ax.set_ylabel("净值")
    ax.legend(fontsize=9)
    ax.grid(alpha=0.3)
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "v3_median_equity.png"), dpi=130)
    plt.close(fig)
    print(df.to_string(index=False))
    print("median", df["年化"].median(), "min", df["年化"].min(), "max", df["年化"].max())


if __name__ == "__main__":
    main()

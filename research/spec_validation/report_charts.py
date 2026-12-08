"""还原体系（A + 第1年 + 前高 + 观察2日）的净值与年度图。"""
import os

import numpy as np
import pandas as pd

import engine
from finalize import load_index

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")
BASE = dict(capital=1_000_000.0, total_layers=10, max_layers_per_stock=3,
            safety=1.0, layer_mode="dynamic", require_fair=True,
            new_signal=True, sell_on_fair=True, valuation="ind_y1",
            signal="a", target_mode="high", obs_days=2)


def series(P, start, end):
    c = dict(BASE); c.update(start=start, end=end)
    r = engine.Sim(P, c).run()
    eq = r["equity"]
    dates = P["dates"]
    i0 = int(np.searchsorted(dates.values, np.datetime64(start)))
    i1 = int(np.searchsorted(dates.values, np.datetime64(end), side="right")) - 1
    csi = load_index("000300.SH").reindex(dates[i0:i1 + 1]).ffill().dropna()
    px = pd.DataFrame(P["adj_close"][i0:i1 + 1], index=dates[i0:i1 + 1])
    me = px.resample("ME").last()
    mret = me.pct_change(fill_method=None).where(lambda x: x.abs() < 0.8)
    ew = (1 + mret.mean(axis=1).dropna()).cumprod()
    return eq, csi, ew


def main():
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
    plt.rcParams["font.sans-serif"] = ["Microsoft YaHei", "SimHei", "DejaVu Sans"]
    plt.rcParams["axes.unicode_minus"] = False
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))

    for start, end, tag, log in [("2020-02-01", "2026-10-29", "2020", False),
                                 ("2013-01-01", "2026-10-29", "2013", True)]:
        eq, csi, ew = series(P, start, end)
        fig, ax = plt.subplots(figsize=(10.5, 4.6))
        ax.plot(eq.index, eq / eq.iloc[0], lw=1.7, label="还原体系（趋势低吸+行业PE+前高目标+观察2日）")
        ax.plot(csi.index, csi / csi.iloc[0], lw=1.1, ls="--", color="tab:orange", label="沪深300")
        ax.plot(ew.index, ew, lw=1.1, ls=":", color="tab:green", label="全A等权（月度）")
        if log:
            ax.set_yscale("log")
        ax.set_title(f"还原体系净值（{start[:4]}-{end[:4]}，初始 100 万）")
        ax.set_ylabel("净值" + ("（对数）" if log else ""))
        ax.legend(fontsize=8)
        ax.grid(alpha=0.3)
        fig.tight_layout()
        fig.savefig(os.path.join(OUT, f"sys_equity_{tag}.png"), dpi=130)
        plt.close(fig)

    # 年度柱状（2013-2026）
    eq, csi, ew = series(P, "2013-01-01", "2026-10-29")
    a = eq.resample("YE").last() / eq.resample("YE").first() - 1
    b = csi.resample("YE").last() / csi.resample("YE").first() - 1
    c = ew.resample("YE").last() / ew.resample("YE").first() - 1
    idx = a.index.year
    fig, ax = plt.subplots(figsize=(11, 4.2))
    x = np.arange(len(idx)); w = 0.27
    ax.bar(x - w, a.values * 100, w, label="还原体系")
    ax.bar(x, b.reindex(a.index).values * 100, w, label="沪深300")
    ax.bar(x + w, c.reindex(a.index).values * 100, w, label="全A等权")
    ax.set_xticks(x); ax.set_xticklabels(idx, rotation=45)
    ax.set_ylabel("年度收益 %"); ax.legend(); ax.grid(alpha=0.3, axis="y")
    ax.set_title("年度收益对比（2013-2026）")
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "sys_yearly_2013.png"), dpi=130)
    plt.close(fig)
    print("saved")


if __name__ == "__main__":
    main()

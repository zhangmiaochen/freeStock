"""用月度再平衡等权组合作为基准，重算年度对比与图表。"""
import json
import os

import numpy as np
import pandas as pd

import engine

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")


def load_index(sym="000300.SH"):
    import glob
    import pyarrow.parquet as pq
    lake = r"D:\workspace\stockTool\CNEquity\data\cnequity\curated"
    frames = []
    for p in sorted(glob.glob(os.path.join(lake, "index_bars", "**", "*.parquet"), recursive=True)):
        t = pq.read_table(p, columns=["symbol", "trade_date", "close"]).to_pandas()
        t = t[t["symbol"] == sym]
        if len(t):
            frames.append(t)
    df = pd.concat(frames, ignore_index=True)
    df["trade_date"] = pd.to_datetime(df["trade_date"])
    return df.drop_duplicates("trade_date").set_index("trade_date")["close"].sort_index()


def main():
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    dates, C = P["dates"], P["adj_close"]
    i0 = int(np.searchsorted(dates.values, np.datetime64("2013-01-01")))
    px = pd.DataFrame(C[i0:], index=dates[i0:])
    me = px.resample("ME").last()
    mret = me.pct_change(fill_method=None).where(lambda x: x.abs() < 0.8)
    ew = mret.mean(axis=1).dropna()
    ew_eq = (1 + ew).cumprod()

    eq = pd.read_csv(os.path.join(OUT, "equity.csv"), index_col=0, parse_dates=True)
    base = eq["B0 基准体系"]
    csi = load_index("000300.SH").reindex(base.index).ffill()

    b0, c0 = base.iloc[0], csi.dropna().iloc[0]
    n = len(base)
    stats = {
        "start": str(base.index[0].date()), "end": str(base.index[-1].date()),
        "base": {"total": float(base.iloc[-1] / b0 - 1), "cagr": float((base.iloc[-1] / b0) ** (244 / n) - 1),
                 "mdd": float((base / base.cummax() - 1).min())},
        "csi300": {"total": float(csi.iloc[-1] / c0 - 1), "cagr": float((csi.iloc[-1] / c0) ** (244 / len(csi)) - 1),
                   "mdd": float((csi / csi.cummax() - 1).min())},
        "ew_monthly": {"total": float(ew_eq.iloc[-1] - 1),
                       "cagr": float(ew_eq.iloc[-1] ** (12 / len(ew_eq)) - 1),
                       "mdd": float((ew_eq / ew_eq.cummax() - 1).min())},
    }
    with open(os.path.join(OUT, "benchmark.json"), "w", encoding="utf-8") as f:
        json.dump(stats, f, ensure_ascii=False, indent=2)

    ann = pd.DataFrame({"base": base.resample("YE").last() / base.resample("YE").first() - 1})
    ann["csi300"] = (csi.resample("YE").last() / csi.resample("YE").first() - 1).reindex(ann.index).values
    ann["ew"] = (ew_eq.resample("YE").last() / ew_eq.resample("YE").first() - 1).reindex(ann.index).values
    ann.index = ann.index.year
    ann = ann.dropna(subset=["base"])
    ann.to_csv(os.path.join(OUT, "yearly.csv"), encoding="utf-8-sig")
    print(ann.round(3).to_string())
    print(json.dumps(stats, ensure_ascii=False, indent=1))

    # 图
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
    plt.rcParams["font.sans-serif"] = ["Microsoft YaHei", "SimHei", "DejaVu Sans"]
    plt.rcParams["axes.unicode_minus"] = False

    fig, ax = plt.subplots(2, 1, figsize=(11, 8), gridspec_kw={"height_ratios": [2, 1]}, sharex=True)
    ax[0].plot(base.index, base / b0, label="体系基准（10层/3层/估值约束/15%目标/2日观察）", lw=1.6)
    ax[0].plot(csi.index, csi / c0, label="沪深300", lw=1.2)
    ax[0].plot(ew_eq.index, ew_eq, label="全A等权（月度再平衡）", lw=1.0, alpha=0.8)
    ax[0].set_yscale("log")
    ax[0].set_ylabel("净值（对数）")
    ax[0].legend(loc="upper left", fontsize=9)
    ax[0].grid(alpha=0.3)
    ax[0].set_title("长期价值研究驱动的波段交易体系：净值与回撤（2013-01 ~ 2026-10，初始 100 万）")
    dd = base / base.cummax() - 1
    ax[1].fill_between(dd.index, dd.values, 0, color="tab:red", alpha=0.4)
    ax[1].set_ylabel("回撤")
    ax[1].grid(alpha=0.3)
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "base_equity.png"), dpi=130)
    plt.close(fig)

    fig, ax = plt.subplots(figsize=(11, 4.2))
    x = np.arange(len(ann))
    w = 0.27
    ax.bar(x - w, ann["base"].values * 100, w, label="体系基准")
    ax.bar(x, ann["csi300"].values * 100, w, label="沪深300")
    ax.bar(x + w, ann["ew"].values * 100, w, label="全A等权")
    ax.set_xticks(x)
    ax.set_xticklabels(ann.index.astype(str), rotation=45)
    ax.set_ylabel("年度收益 %")
    ax.legend()
    ax.grid(alpha=0.3, axis="y")
    ax.set_title("年度收益对比")
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "base_yearly.png"), dpi=130)
    plt.close(fig)
    print("saved charts")


if __name__ == "__main__":
    main()

"""规格书 V1.0 交易体系的回测实验。只读面板，不改系统代码。

用法: python run_experiments.py
输出: results/summary.csv, equity.csv, trades_base.csv, yearly.csv, diagnostics.json, *.png
"""
import glob
import json
import os

import numpy as np
import pandas as pd
import pyarrow.parquet as pq

import engine

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")
os.makedirs(OUT, exist_ok=True)
LAKE = r"D:\workspace\stockTool\CNEquity\data\cnequity\curated"

BASE = dict(start="2013-01-01", end="2026-10-29", capital=1_000_000.0,
            total_layers=10, max_layers_per_stock=3, safety=0.9,
            target_pct=0.15, obs_days=2, signal="a", require_fair=True,
            new_signal=True, sell_on_fair=True, layer_mode="fixed")


def cfg(**kw):
    d = dict(BASE)
    d.update(kw)
    return d


EXPS = [
    ("B0 基准体系", cfg()),
    ("E1 去掉合理价值约束", cfg(require_fair=False)),
    ("E2 不要求新信号(跌8%补仓)", cfg(new_signal=False, avg_down=0.08)),
    ("E3 取消单股3层上限", cfg(max_layers_per_stock=10)),
    ("E4 取消波段目标(只按合理价值卖)", cfg(target_pct=9.99)),
    ("E5 观察期1天", cfg(obs_days=1)),
    ("E6 观察期3天", cfg(obs_days=3)),
    ("E7 波段目标10%", cfg(target_pct=0.10)),
    ("E8 波段目标20%", cfg(target_pct=0.20)),
    ("E9 增加-15%止损(规格外)", cfg(stop_loss=0.15)),
    ("E10 单日暴涨卖1/3", cfg(spike_rule=True)),
    ("E11 换用信号B(简单回踩)", cfg(signal="b")),
    ("E12 买入价=合理价值(无9折)", cfg(safety=1.0)),
    ("E13 买入价=合理价值8折", cfg(safety=0.8)),
    ("E14 最多同时5只", cfg(max_stocks=5)),
    ("E15 每日最多1只", cfg(one_per_day=True)),
    ("E16 动态层金额", cfg(layer_mode="dynamic")),
    ("E17 不用观察期(只按目标卖)", cfg(sell_on_fair=False)),
    ("E18 企业质量门槛ROE>=8", cfg(min_roe=8)),
    ("E19 企业质量门槛ROE>=15", cfg(min_roe=15)),
    ("B1 基准@2013-2018", cfg(start="2013-01-01", end="2018-12-31")),
    ("B2 基准@2019-2026", cfg(start="2019-01-01", end="2026-10-29")),
    ("B3 基准@2016-2026", cfg(start="2016-01-01", end="2026-10-29")),
]


def load_index(sym="000300.SH"):
    frames = []
    for p in sorted(glob.glob(os.path.join(LAKE, "index_bars", "**", "*.parquet"), recursive=True)):
        t = pq.read_table(p, columns=["symbol", "trade_date", "close"]).to_pandas()
        t = t[t["symbol"] == sym]
        if len(t):
            frames.append(t)
    df = pd.concat(frames, ignore_index=True)
    df["trade_date"] = pd.to_datetime(df["trade_date"])
    return df.drop_duplicates("trade_date").set_index("trade_date")["close"].sort_index()


def diagnostics(P, res, bench):
    tr = res["trades"]
    dates = P["dates"]
    syms = P["symbols"]
    C = P["adj_close"]
    dpos = {d: i for i, d in enumerate(dates)}
    out = {}
    if not len(tr):
        return out

    g = tr.groupby("reason").agg(n=("ret", "size"), avg_ret=("ret", "mean"),
                                 win=("ret", lambda x: (x > 0).mean()))
    out["exit_reasons"] = {k: {"n": int(v["n"]), "avg_ret": float(v["avg_ret"]),
                               "win": float(v["win"])} for k, v in g.iterrows()}
    out["worst_trade"] = float(tr.ret.min())
    out["best_trade"] = float(tr.ret.max())
    out["avg_qty_value"] = float((tr.price * tr.qty).mean())

    # 卖飞：最后一次卖出后 20/60 个交易日的最高价
    last = tr.sort_values("date").groupby("symbol").tail(1)
    c20, c60 = [], []
    for row in last.itertuples():
        i = dpos.get(pd.Timestamp(row.date))
        if i is None:
            continue
        j = syms.get_loc(row.symbol)
        for arr, h in ((c20, 20), (c60, 60)):
            fwd = C[i + 1:i + 1 + h, j]
            fwd = fwd[np.isfinite(fwd)]
            if len(fwd):
                arr.append(float(fwd.max() / row.price - 1))
    out["sell_then_max_20d_mean"] = float(np.nanmean(c20)) if c20 else None
    out["sell_then_max_60d_mean"] = float(np.nanmean(c60)) if c60 else None
    out["sell_then_up20_20d"] = float(np.mean(np.array(c20) > 0.20)) if c20 else None
    out["sell_then_up20_60d"] = float(np.mean(np.array(c60) > 0.20)) if c60 else None
    out["n_final_exits"] = int(len(c20))

    # 持仓天数分布
    closed = tr.groupby(["symbol", "buy_date"]).agg(hold=("hold_days", "max"), pnl=("pnl", "sum"))
    out["hold_quantiles"] = {str(q): float(closed.hold.quantile(q)) for q in (0.1, 0.25, 0.5, 0.75, 0.9)}
    out["pnl_quantiles"] = {str(q): float(closed.pnl.quantile(q)) for q in (0.1, 0.25, 0.5, 0.75, 0.9)}
    out["top5_loss"] = float(closed.pnl.nsmallest(5).sum())
    out["top5_win"] = float(closed.pnl.nlargest(5).sum())
    return out


def make_charts(eq, bench, annual, path_prefix):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt
    plt.rcParams["font.sans-serif"] = ["Microsoft YaHei", "SimHei", "DejaVu Sans"]
    plt.rcParams["axes.unicode_minus"] = False

    base = eq["B0 基准体系"]
    b = bench.reindex(eq.index).ffill()
    fig, ax = plt.subplots(2, 1, figsize=(11, 8), gridspec_kw={"height_ratios": [2, 1]}, sharex=True)
    ax[0].plot(base.index, base / base.iloc[0], label="体系基准（10层/3层/估值约束）", lw=1.6)
    ax[0].plot(b.index, b / b.iloc[0], label="沪深300", lw=1.2)
    ax[0].set_yscale("log")
    ax[0].set_ylabel("净值（对数）")
    ax[0].legend()
    ax[0].grid(alpha=0.3)
    ax[0].set_title("长期价值研究驱动的波段交易体系：净值与回撤（2013-2026，1,000,000 初始资金）")
    dd = base / base.cummax() - 1
    ax[1].fill_between(dd.index, dd.values, 0, color="tab:red", alpha=0.4)
    ax[1].set_ylabel("回撤")
    ax[1].grid(alpha=0.3)
    fig.tight_layout()
    fig.savefig(path_prefix + "_equity.png", dpi=130)
    plt.close(fig)

    fig, ax = plt.subplots(figsize=(11, 4.2))
    idx = annual.index.astype(str)
    x = np.arange(len(idx))
    w = 0.27
    ax.bar(x - w, annual["base"].values * 100, w, label="体系基准")
    ax.bar(x, annual["csi300"].values * 100, w, label="沪深300")
    ax.bar(x + w, annual["ew"].values * 100, w, label="全市场等权")
    ax.set_xticks(x)
    ax.set_xticklabels(idx, rotation=45)
    ax.set_ylabel("年度收益 %")
    ax.legend()
    ax.grid(alpha=0.3, axis="y")
    ax.set_title("年度收益对比")
    fig.tight_layout()
    fig.savefig(path_prefix + "_yearly.png", dpi=130)
    plt.close(fig)


def main():
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    dates = P["dates"]
    C = P["adj_close"]
    r = np.diff(C, axis=0) / C[:-1]
    r = np.where(np.isfinite(r) & (np.abs(r) < 0.5), r, np.nan)
    ew = pd.Series(np.nanmean(r, axis=1), index=dates[1:])
    bench = load_index("000300.SH")

    rows, curves, base_res = [], {}, None
    for name, c in EXPS:
        res = engine.Sim(P, c).run()
        st = engine.stats(res)
        st["name"] = name
        st["cfg"] = json.dumps({k: v for k, v in c.items() if k in
                                ("safety", "target_pct", "obs_days", "signal", "require_fair",
                                 "new_signal", "stop_loss", "max_layers_per_stock", "max_stocks",
                                 "min_roe", "avg_down", "sell_on_fair", "layer_mode")},
                               ensure_ascii=False)
        rows.append(st)
        curves[name] = res["equity"]
        if name.startswith("B0"):
            base_res = res
            res["trades"].to_csv(os.path.join(OUT, "trades_base.csv"), index=False, encoding="utf-8-sig")
            res["buys"].to_csv(os.path.join(OUT, "buys_base.csv"), index=False, encoding="utf-8-sig")
        print(f"{name:34s} CAGR={st['cagr']*100:6.2f}%  DD={st['max_dd']*100:6.1f}%  "
              f"Sharpe={st['sharpe']:.2f}  交易={st.get('round_trips', 0)}  "
              f"胜率={st.get('win_rate', 0)*100:.1f}%  仓位={st['avg_exposure']*100:.0f}%", flush=True)

    df = pd.DataFrame(rows)
    cols = ["name", "start", "end", "years", "total_return", "cagr", "vol", "sharpe", "max_dd",
            "calmar", "avg_exposure", "round_trips", "win_rate", "avg_win", "avg_loss",
            "profit_factor", "avg_hold_days", "n_buys", "n_sells", "cfg"]
    df = df[[c for c in cols if c in df.columns]]
    df.to_csv(os.path.join(OUT, "summary.csv"), index=False, encoding="utf-8-sig")

    eq = pd.DataFrame(curves)
    eq.to_csv(os.path.join(OUT, "equity.csv"), encoding="utf-8-sig")

    b = bench.reindex(eq.index).ffill().dropna()
    b0 = b.iloc[0]
    bench_stats = {
        "name": "沪深300", "start": str(b.index[0].date()), "end": str(b.index[-1].date()),
        "total_return": b.iloc[-1] / b0 - 1,
        "cagr": (b.iloc[-1] / b0) ** (244 / len(b)) - 1,
        "max_dd": (b / b.cummax() - 1).min(),
    }
    ew2 = ew.reindex(eq.index).fillna(0)
    ew_eq = (1 + ew2).cumprod()
    bench_stats["ew_total_return"] = ew_eq.iloc[-1] - 1
    bench_stats["ew_cagr"] = ew_eq.iloc[-1] ** (244 / len(ew_eq)) - 1
    bench_stats["ew_max_dd"] = (ew_eq / ew_eq.cummax() - 1).min()
    with open(os.path.join(OUT, "benchmark.json"), "w", encoding="utf-8") as f:
        json.dump({k: float(v) if not isinstance(v, str) else v for k, v in bench_stats.items()},
                  f, ensure_ascii=False, indent=2)
    eqb = eq["B0 基准体系"]
    ann = pd.DataFrame({"base": eqb.resample("YE").last() / eqb.resample("YE").first() - 1})
    ann["csi300"] = (b.resample("YE").last() / b.resample("YE").first() - 1).values
    ann["ew"] = (ew_eq.resample("YE").last() / ew_eq.resample("YE").first() - 1).values
    ann.index = ann.index.year
    ann.to_csv(os.path.join(OUT, "yearly.csv"), encoding="utf-8-sig")
    print(ann.round(3).to_string())
    print(json.dumps({k: round(float(v), 4) if not isinstance(v, str) else v
                      for k, v in bench_stats.items()}, ensure_ascii=False, indent=1))

    if base_res is not None:
        diag = diagnostics(P, base_res, b)
        with open(os.path.join(OUT, "diagnostics.json"), "w", encoding="utf-8") as f:
            json.dump(diag, f, ensure_ascii=False, indent=2, default=float)
        print(json.dumps(diag, ensure_ascii=False, indent=1, default=float))

    try:
        make_charts(eq, bench, ann, os.path.join(OUT, "base"))
        print("charts saved")
    except Exception as e:
        print("chart failed:", e)


if __name__ == "__main__":
    main()

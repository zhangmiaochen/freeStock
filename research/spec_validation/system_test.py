"""按还原后的体系跑一套确定配置，输出完整测试结果。

还原口径（每个歧义点只做一个选择，理由写在报告里）：
  买点     系统自带的趋势低吸（Q001 唯一可复现的实现）
  合理 PE  申万一级行业 PE 中位数（5.4：以行业平均 PE 为基础）
  预测年度 第 1 年（最保守，不外推两年）
  目标     前高压力位（M07：压力位；60 日高点，低于成本 8% 时退 120 日，再退 +20%）
  观察期   2 个交易日（10.2：1~2 天，取上界）
  分层     10 层 / 单股 3 层 / 每层 = 当前净值 10%（8.2 字面）
  买入门槛 股价 ≤ 合理价值（5.6 硬约束），90% 只作参考
"""
import json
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


def diag(P, cfg, label):
    res = engine.Sim(P, cfg).run()
    st = engine.stats(res)
    tr = res["trades"]
    dates, syms = P["dates"], P["symbols"]
    dpos = {d: i for i, d in enumerate(dates)}
    out = {"label": label, "start": st["start"], "end": st["end"],
           "cagr": st["cagr"], "mdd": st["max_dd"], "sharpe": st["sharpe"],
           "vol": st["vol"], "exposure": st["avg_exposure"],
           "layers": float(res["layers"].mean()), "stocks": float(res["npos"].mean()),
           "buys": st.get("n_buys", 0), "round_trips": st.get("round_trips", 0),
           "win_rate": st.get("win_rate", 0), "avg_win": st.get("avg_win", 0),
           "avg_loss": st.get("avg_loss", 0), "pf": st.get("profit_factor", None),
           "hold": st.get("avg_hold_days", 0)}
    g = tr.groupby("reason").agg(n=("ret", "size"), avg=("ret", "mean"), win=("ret", lambda x: (x > 0).mean()))
    out["exit"] = {k: {"n": int(v["n"]), "avg": float(v["avg"]), "win": float(v["win"])} for k, v in g.iterrows()}
    b = res["buys"]
    out["layer_dist"] = {int(k): int(v) for k, v in b["layer"].value_counts().sort_index().items()}
    eq = res["equity"]
    ann = eq.resample("YE").last() / eq.resample("YE").first() - 1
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
    out["post20"] = float(np.nanmean(c20)) if c20 else None
    out["post60"] = float(np.nanmean(c60)) if c60 else None
    out["post60_up20"] = float(np.mean(np.array(c60) > 0.2)) if c60 else None
    return out, res


def bench(P, start, end):
    dates = P["dates"]
    i0 = int(np.searchsorted(dates.values, np.datetime64(start)))
    i1 = int(np.searchsorted(dates.values, np.datetime64(end), side="right")) - 1
    csi = load_index("000300.SH").reindex(dates[i0:i1 + 1]).ffill().dropna()
    px = pd.DataFrame(P["adj_close"][i0:i1 + 1], index=dates[i0:i1 + 1])
    me = px.resample("ME").last()
    mret = me.pct_change(fill_method=None).where(lambda x: x.abs() < 0.8)
    ew = (1 + mret.mean(axis=1).dropna()).cumprod()
    return {
        "csi_cagr": float((csi.iloc[-1] / csi.iloc[0]) ** (244 / len(csi)) - 1),
        "csi_mdd": float((csi / csi.cummax() - 1).min()),
        "ew_cagr": float(ew.iloc[-1] ** (12 / len(ew)) - 1),
        "ew_mdd": float((ew / ew.cummax() - 1).min()),
        "csi": csi, "ew": ew,
    }


def main():
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    out = {}
    for label, start, end in [("2020-02~2026-10", "2020-02-01", "2026-10-29"),
                              ("2013-01~2026-10", "2013-01-01", "2026-10-29")]:
        c = dict(BASE); c.update(start=start, end=end)
        d, res = diag(P, c, label)
        b = bench(P, start, end)
        d["bench"] = {k: v for k, v in b.items() if k not in ("csi", "ew")}
        out[label] = d
        print(f"\n=== {label} ===")
        print(f"CAGR {d['cagr']*100:.2f}%  DD {d['mdd']*100:.1f}%  Sharpe {d['sharpe']:.2f}  "
              f"仓位 {d['exposure']*100:.0f}%  层 {d['layers']:.2f}  股 {d['stocks']:.2f}")
        print("退出:", json.dumps(d["exit"], ensure_ascii=False))
        print("层级:", d["layer_dist"])
        print("年度:", {k: round(v * 100, 1) for k, v in d["yearly"].items()})
        print(f"卖飞 20d {d['post20']*100:.1f}% 60d {d['post60']*100:.1f}% >20%@60d {d['post60_up20']*100:.0f}%")
        print("基准:", {k: round(v * 100, 1) for k, v in d["bench"].items()})
        res["equity"].to_frame("equity").to_csv(os.path.join(OUT, f"sys_equity_{start[:4]}.csv"))
        res["trades"].to_csv(os.path.join(OUT, f"sys_trades_{start[:4]}.csv"), index=False, encoding="utf-8-sig")

    # 归因（同一配置，逐个变体）
    c0 = dict(BASE); c0.update(start="2020-02-01", end="2026-10-29")
    variants = [
        ("基准（还原体系）", {}),
        ("去掉估值硬约束", {"require_fair": False}),
        ("跌8%补仓/无新信号", {"new_signal": False, "avg_down": 0.08}),
        ("-15%止损（规格外）", {"stop_loss": 0.15}),
        ("取消单股3层上限", {"max_layers_per_stock": 10}),
        ("买入≤0.9×合理价值", {"safety": 0.9}),
        ("固定10万/层", {"layer_mode": "fixed"}),
        ("关闭观察期", {"sell_on_fair": False}),
        ("目标改固定15%", {"target_mode": "pct", "target_pct": 0.15}),
        ("预测第2年", {"valuation": "ind_y2"}),
        ("观察期1日", {"obs_days": 1}),
    ]
    rows = []
    for name, kw in variants:
        c = dict(c0); c.update(kw)
        r = engine.Sim(P, c).run(); s = engine.stats(r)
        rows.append({"变体": name, "年化": s["cagr"], "回撤": s["max_dd"],
                     "Sharpe": s["sharpe"], "买入": s.get("n_buys", 0),
                     "批次": s.get("round_trips", 0), "胜率": s.get("win_rate", 0)})
        print(f"{name:20s} {s['cagr']*100:6.2f}% {s['max_dd']*100:7.1f}% Sharpe {s['sharpe']:.2f}")
    df = pd.DataFrame(rows)
    df.to_csv(os.path.join(OUT, "sys_ablation.csv"), index=False, encoding="utf-8-sig")
    out["ablation"] = rows

    with open(os.path.join(OUT, "sys_test.json"), "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, indent=2, default=float)


if __name__ == "__main__":
    main()

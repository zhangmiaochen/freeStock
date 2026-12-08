"""波段目标算法（Q003）敏感性：固定百分比 / 前高压力位 / ATR 倍数 / 不设目标。

规格书没有规定目标算法，15% 只是代理值之一。本脚本量化"目标设多高、用什么方法"的影响。
输出的每行含两种层金额口径（fixed / dynamic）。
"""
import json
import os

import numpy as np
import pandas as pd

import engine

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "results")

BASE = dict(start="2013-01-01", end="2026-10-29", capital=1_000_000.0,
            total_layers=10, max_layers_per_stock=3, safety=0.9,
            target_pct=0.15, target_mode="pct", obs_days=2, signal="a",
            require_fair=True, new_signal=True, sell_on_fair=True, layer_mode="fixed")

CASES = [("不设目标", dict(target_pct=9.99))]
CASES += [(f"固定 {int(p*100)}%", dict(target_pct=p)) for p in
          (0.08, 0.10, 0.12, 0.15, 0.20, 0.25, 0.30, 0.40, 0.50)]
CASES += [("前高压力位(60/120日)", dict(target_mode="high"))]
CASES += [(f"ATR×{k}", dict(target_mode="atr", target_atr=k)) for k in (4, 6, 8)]


def main():
    P = engine.load_panels(os.path.join(HERE, "cache", "panels.npz"))
    rows = []
    for label, kw in CASES:
        for mode in ("fixed", "dynamic"):
            c = dict(BASE)
            c.update(kw)
            c["layer_mode"] = mode
            res = engine.Sim(P, c).run()
            st = engine.stats(res)
            tr = res["trades"]
            reasons = tr.reason.value_counts(normalize=True).to_dict() if len(tr) else {}
            rows.append({
                "目标算法": label, "层金额": mode,
                "年化": round(st["cagr"], 4), "最大回撤": round(st["max_dd"], 4),
                "Sharpe": round(st["sharpe"], 3), "平均仓位": round(st["avg_exposure"], 3),
                "交易数": st.get("round_trips", 0),
                "胜率": round(st.get("win_rate", 0), 3),
                "平均盈利": round(st.get("avg_win", 0), 3),
                "平均亏损": round(st.get("avg_loss", 0), 3),
                "平均持仓天数": round(st.get("avg_hold_days", 0), 1),
                "目标价卖出占比": round(reasons.get("波段目标", 0) + reasons.get("波段目标-次日", 0), 3),
                "观察期卖出占比": round(reasons.get("合理价值观察期", 0), 3),
            })
            print(f"{label:16s} {mode:8s} CAGR={st['cagr']*100:6.2f}% DD={st['max_dd']*100:6.1f}% "
                  f"Sharpe={st['sharpe']:.2f} 交易={st.get('round_trips',0):4d} "
                  f"目标卖={rows[-1]['目标价卖出占比']:.0%}", flush=True)

    df = pd.DataFrame(rows)
    df.to_csv(os.path.join(OUT, "target_sweep.csv"), index=False, encoding="utf-8-sig")
    print(df.to_string(index=False))


if __name__ == "__main__":
    main()

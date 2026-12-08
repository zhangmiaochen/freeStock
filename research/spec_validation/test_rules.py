"""规则一致性测试：用合成行情逐条验证规格书的强制规则。

不依赖真实行情，只判定"程序行为是否符合规则"，与收益无关。
运行：python test_rules.py
"""
import numpy as np
import pandas as pd

import engine


def make_panel(prices, fair_px, signal_days=(), n_stocks=1, shares=100.0):
    prices = np.asarray(prices, dtype=np.float64)
    T = len(prices)
    close = np.repeat(prices[:, None], n_stocks, axis=1)
    open_ = close.copy()
    mcap = close * shares
    fair = np.repeat(np.asarray(fair_px, dtype=np.float64)[:, None], n_stocks, axis=1) * shares
    uni = np.ones((T, n_stocks), dtype=bool)
    sig = np.zeros((T, n_stocks), dtype=bool)
    for d in signal_days:
        sig[d, :] = True
    dates = pd.bdate_range("2020-01-01", periods=T)
    syms = pd.Index([f"T{i:02d}.SZ" for i in range(n_stocks)])
    Z = np.zeros((T, n_stocks), dtype=bool)
    return {
        "dates": dates, "symbols": syms,
        "adj_close": close.astype(np.float32), "adj_open": open_.astype(np.float32),
        "mcap": mcap.astype(np.float32), "fair_cap": fair.astype(np.float32),
        "universe": uni, "sig_a": sig, "sig_b": sig.copy(), "sig_c": Z,
        "fair_cap_ind_y1": fair.astype(np.float32), "fair_cap_ind_y2": fair.astype(np.float32),
        "amount": np.full((T, n_stocks), 1e9, dtype=np.float32),
        "roe": np.full((T, n_stocks), 15.0, dtype=np.float32),
    }


BASE = dict(start="2020-01-01", end="2021-12-31", capital=1_000_000.0,
            total_layers=10, max_layers_per_stock=3, safety=1.0,
            layer_mode="fixed", require_fair=True, new_signal=True,
            sell_on_fair=True, valuation="own", signal="a",
            target_mode="pct", target_pct=9.99, obs_days=2)


def run(P, **kw):
    c = dict(BASE)
    c.update(kw)
    return engine.Sim(P, c).run()


def main():
    results = []

    def check(name, cond, note=""):
        results.append((name, bool(cond), note))
        print(f"[{'PASS' if cond else 'FAIL'}] {name}  {note}")

    # T1 R003：股价 > 合理价值不买；≤ 合理价值才买
    p = np.full(40, 101.0); p[10] = 101.0
    P = make_panel(p, np.full(40, 100.0), [10])
    r = run(P)
    check("T1a R003 股价101>合理价值100 → 不买", len(r["buys"]) == 0, f"买{len(r['buys'])}")
    p2 = np.full(40, 100.0)
    P = make_panel(p2, np.full(40, 100.0), [10])
    r = run(P)
    check("T1b R003 股价=合理价值 → 允许买", len(r["buys"]) == 1, f"买{len(r['buys'])}")

    # T2 R004：同一信号持续存在只买一次；新信号再买
    p = np.full(60, 10.0)
    P = make_panel(p, np.full(60, 20.0), [10, 11, 12, 20])
    r = run(P)
    check("T2 R004 连续4天同信号只成交1次", len(r["buys"]) == 2,
          f"两个独立信号(10-12 与 20) → 买{len(r['buys'])}")

    # T3 R005：单股 3 层上限
    p = np.full(80, 10.0)
    P = make_panel(p, np.full(80, 20.0), [10, 20, 30, 40])
    r = run(P)
    check("T3 R005 4个新信号 → 最多3层", len(r["buys"]) == 3, f"买{len(r['buys'])}")

    # T4 R006/R007：10 层上限、每层=净值10%
    p = np.full(60, 10.0)
    P = make_panel(p, np.full(60, 20.0), [10], n_stocks=12)
    r = run(P)
    check("T4a R006 12只同时出信号 → 最多10层", len(r["buys"]) == 10, f"买{len(r['buys'])}")
    amt = r["buys"]["amount"].mean() if len(r["buys"]) else 0
    check("T4b R007 每层≈账户10%", abs(amt - 100000) < 2000, f"均额 {amt:.0f}")

    # T5 R008：无新信号不因下跌补仓
    p = np.full(60, 10.0); p[20:] = 7.0
    P = make_panel(p, np.full(60, 20.0), [10])
    r = run(P)
    check("T5 R008 跌30%无新信号 → 不加层", len(r["buys"]) == 1, f"买{len(r['buys'])}")

    # T6 R010 分批：目标触发后 50%+50%，两个交易日
    p = np.full(60, 10.0); p[20:] = 11.5
    P = make_panel(p, np.full(60, 20.0), [10])
    r = run(P, target_pct=0.10)
    tr = r["trades"]
    check("T6a R010 目标价触发 → 分2笔卖", len(tr) == 2, f"卖{len(tr)}笔")
    check("T6b R010 两笔数量各半", len(tr) == 2 and abs(tr.qty.iloc[0] - tr.qty.iloc[1]) <= 100,
          f"{tr.qty.tolist() if len(tr) else []}")
    # 目标 11.0 在第 21 天收盘触发（close=11.5），次日开盘成交 11.5 —— 成交价可以高于目标
    check("T6c R009 目标在收盘触发、次日开盘成交",
          len(tr) == 2 and tr.date.iloc[0] == pd.Timestamp("2020-01-30") and abs(tr.price.iloc[0] - 11.5) < 0.01,
          f"{tr.date.tolist() if len(tr) else []} @ {tr.price.tolist() if len(tr) else []}")

    # T7 R013–R015 观察期
    p = np.full(60, 10.0)
    p[20] = 12.5; p[21] = 11.0  # 第1天站上，第2天跌回 → 取消
    P = make_panel(p, np.full(60, 12.0), [10])
    r = run(P, obs_days=2)
    check("T7a R014 只站上1天就跌回 → 不卖", len(r["trades"]) == 0, f"卖{len(r['trades'])}")

    p = np.full(60, 10.0); p[20] = 12.5; p[21] = 12.6; p[22] = 12.7
    P = make_panel(p, np.full(60, 12.0), [10])
    r = run(P, obs_days=2)
    check("T7b R013 连续2天站上 → 卖出", len(r["trades"]) == 2, f"卖{len(r['trades'])}笔")
    check("T7c R010 观察期也分2笔", len(r["trades"]) == 2, "")

    # T8 R009：两次买入各自独立目标
    p = np.full(60, 10.0); p[15:25] = 9.0; p[25:] = 9.2
    P = make_panel(p, np.full(60, 20.0), [10, 20])
    r = run(P, target_pct=0.10)
    tgt = r["buys"]["price"].tolist()
    check("T8 R009 两笔买入价格不同 → 目标各自独立",
          len(tgt) == 2 and abs(tgt[0] - tgt[1]) > 0.5, f"买价 {tgt}")

    # T9 R008/9.5：单日暴涨不自动卖（只提醒）
    p = np.full(60, 10.0); p[21] = 11.2; p[22:] = 11.2
    P = make_panel(p, np.full(60, 20.0), [10])
    r = run(P, target_pct=9.99, obs_days=99)  # 关掉目标与观察期
    check("T9 Q009 单日+12%不自动卖", len(r["trades"]) == 0, f"卖{len(r['trades'])}")

    # T10 R007：动态分层 = 当前净值10%
    p = np.full(60, 10.0)
    P = make_panel(p, np.full(60, 20.0), [10], n_stocks=3)
    r = run(P, layer_mode="dynamic")
    amt = r["buys"]["amount"].mean() if len(r["buys"]) else 0
    check("T10 R007 动态分层≈净值10%", abs(amt - 100000) < 2000, f"均额 {amt:.0f}")

    ok = sum(1 for _, c, _ in results if c)
    print(f"\n通过 {ok}/{len(results)}")
    return 0 if ok == len(results) else 1


if __name__ == "__main__":
    raise SystemExit(main())

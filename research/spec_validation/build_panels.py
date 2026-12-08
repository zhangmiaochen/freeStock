"""为「长期价值研究驱动的波段交易」需求规格（V1.0）构建验证用面板。

只读数据湖与既有 cache，不改动任何系统代码。
输出 research/spec_validation/cache/panels.npz + meta.json

面板口径（全部 PIT，只用当日已公告数据）：
  adj_close / adj_open   前复权价（沿用 research/new_strategy/bt.py 的跳空识别法）
  close_raw              原始收盘价（用于市值）
  amount                 成交额
  mcap                   总市值 = close_raw * total_shares(change_date PIT)
  np_ttm                 滚动 12 个月归母净利润（由累计报表还原）
  growth                 预测增速（min(净利同比, 营收同比)，clip[-20%, 25%]）
  fair_pe                合理 PE（个股近 3 年季度 PE 中位数，clip[5,60]，不足 8 期用全市场中位数）
  fair_cap               np_ttm*(1+growth)*fair_pe  —— 与 mcap 同口径，比值即「股价/合理价值」
  universe               可交易域：上市满 250 交易日、价格>1.5、20 日均额>2000 万、非 ST、盈利、有股本
  sig_a / sig_b          两套买入条件（A=系统已实现的趋势低吸形态；B=简单回踩）
"""
import glob
import json
import os

import numpy as np
import pandas as pd
import pyarrow.parquet as pq

LAKE = r"D:\workspace\stockTool\CNEquity\data\cnequity\curated"
PX = r"D:\workspace\go\stockSoft\freeStock\research\new_strategy\cache\px.npz"
FIN = r"D:\workspace\go\stockSoft\freeStock\research\new_strategy\cache\fin.parquet"
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "cache")
os.makedirs(OUT, exist_ok=True)


def log(*a):
    print(*a, flush=True)


# ---------------------------------------------------------------- 价格
def load_prices():
    z = np.load(PX, allow_pickle=True)
    dates = pd.to_datetime(z["dates"].astype(str), format="%Y%m%d")
    symbols = pd.Index(z["symbols"])
    close = z["close"].astype(np.float64)
    open_ = z["open"].astype(np.float64)
    amount = z["amount"].astype(np.float64)

    # 前复权：把 -22% 以下的跳空视为除权除息/送转（A 股涨跌停限制内不可能出现）
    r = np.full_like(close, np.nan)
    r[1:] = close[1:] / close[:-1] - 1
    jump = np.nan_to_num(r, nan=0.0) < -0.22
    mult = np.where(jump, 1.0 + np.nan_to_num(r, nan=0.0), 1.0)
    rev = np.cumprod(mult[::-1], axis=0)[::-1]
    factor = np.ones_like(close)
    factor[:-1] = rev[1:]
    adj_close = close * factor
    adj_open = open_ * factor
    log(f"prices: {close.shape}, jumps={int(jump.sum())}, "
        f"{dates[0].date()}~{dates[-1].date()}")
    return dates, symbols, adj_close, adj_open, close, amount


# ---------------------------------------------------------------- 股本
def build_shares(dates, symbols):
    parts = sorted(glob.glob(os.path.join(LAKE, "share_structure", "**", "*.parquet"), recursive=True))
    frames = []
    for p in parts:
        frames.append(pq.read_table(p, columns=["symbol", "change_date", "total_shares"]).to_pandas())
    df = pd.concat(frames, ignore_index=True)
    df = df[df["symbol"].str.endswith((".SH", ".SZ"))]
    df["change_date"] = pd.to_datetime(df["change_date"], errors="coerce")
    df = df.dropna(subset=["change_date", "total_shares"])
    df = df[df["total_shares"] > 0]
    df = df.sort_values(["symbol", "change_date"]).drop_duplicates(["symbol", "change_date"], keep="last")

    T, N = len(dates), len(symbols)
    shares = np.full((T, N), np.nan, np.float32)
    dint = dates.values.astype("datetime64[D]").astype(np.int64)
    col = {s: i for i, s in enumerate(symbols)}
    n_hit = 0
    for sym, g in df.groupby("symbol", sort=False):
        j = col.get(sym)
        if j is None:
            continue
        ev = g["change_date"].values.astype("datetime64[D]").astype(np.int64)
        vv = g["total_shares"].values.astype(np.float32)
        idx = np.searchsorted(ev, dint, side="right") - 1
        ok = idx >= 0
        shares[ok, j] = vv[idx[ok]]
        n_hit += 1
    log(f"shares: {n_hit} symbols mapped, coverage={np.isfinite(shares).mean():.2%}")
    return shares


# ---------------------------------------------------------------- 财报
def _to_q(rp):
    rp = str(rp)
    return int(rp[:4]), int(rp[-1])


def build_fin_panels(dates, symbols):
    fin = pd.read_parquet(FIN)
    fin = fin.dropna(subset=["announce_date"])
    fin["announce_date"] = pd.to_datetime(fin["announce_date"])
    T, N = len(dates), len(symbols)
    dint = dates.values.astype("datetime64[D]").astype(np.int64)
    col = {s: i for i, s in enumerate(symbols)}
    np_ttm = np.full((T, N), np.nan, np.float32)
    growth = np.full((T, N), np.nan, np.float32)
    roe_p = np.full((T, N), np.nan, np.float32)

    n_ttm = 0
    for sym, g in fin.groupby("symbol", sort=False):
        j = col.get(sym)
        if j is None:
            continue
        recs = {}
        for row in g.itertuples(index=False):
            y, q = _to_q(row.report_period)
            recs[(y, q)] = row
        rows = []
        for (y, q), row in recs.items():
            npv = row.net_profit
            if npv is None or not np.isfinite(npv):
                continue
            ann = row.announce_date
            if q == 4:
                ttm, avail = npv, ann
            else:
                a_prev = recs.get((y - 1, 4))
                q_prev = recs.get((y - 1, q))
                if a_prev is None or q_prev is None:
                    continue
                if not (np.isfinite(a_prev.net_profit) and np.isfinite(q_prev.net_profit)):
                    continue
                ttm = npv + a_prev.net_profit - q_prev.net_profit
                avail = max(ann, a_prev.announce_date, q_prev.announce_date)
            yoy_np = row.net_profit_yoy if np.isfinite(row.net_profit_yoy) else np.nan
            yoy_rev = row.revenue_yoy if np.isfinite(row.revenue_yoy) else np.nan
            if np.isfinite(yoy_np) and np.isfinite(yoy_rev):
                gv = min(yoy_np, yoy_rev) / 100.0
            elif np.isfinite(yoy_np):
                gv = yoy_np / 100.0
            elif np.isfinite(yoy_rev):
                gv = yoy_rev / 100.0
            else:
                gv = 0.0
            gv = float(np.clip(gv, -0.20, 0.25))
            rov = row.roe if np.isfinite(row.roe) else np.nan
            if np.isfinite(rov) and q in (1, 2, 3):
                rov = rov * 4.0 / q  # 累计 ROE 年化，避免季度间不可比
            rows.append((avail, ttm, gv, rov))
        if not rows:
            continue
        rows.sort()
        ann = np.array([r[0] for r in rows], dtype="datetime64[ns]")
        ttm = np.array([r[1] for r in rows], dtype=np.float64)
        gv = np.array([r[2] for r in rows], dtype=np.float64)
        rov = np.array([r[3] for r in rows], dtype=np.float64)
        _, keep = np.unique(ann, return_index=True)
        ann, ttm, gv, rov = ann[keep], ttm[keep], gv[keep], rov[keep]
        idx = np.searchsorted(ann.astype("datetime64[D]").astype(np.int64), dint, side="right") - 1
        ok = idx >= 0
        np_ttm[ok, j] = ttm[idx[ok]]
        growth[ok, j] = gv[idx[ok]]
        roe_p[ok, j] = rov[idx[ok]]
        n_ttm += 1
    log(f"np_ttm: {n_ttm} symbols, coverage={np.isfinite(np_ttm).mean():.2%}")
    return np_ttm, growth, roe_p


# ---------------------------------------------------------------- 合理 PE
def build_fair_pe(dates, mcap, np_ttm):
    """季度采样 PE，取个股近 12 个季度中位数；不足 8 期用当季全市场中位数。"""
    q_end = pd.Series(dates).groupby([dates.year, dates.quarter]).last()
    qpos = np.array([dates.get_loc(d) for d in q_end.values])
    pe_q = np.where(np_ttm[qpos] > 0, mcap[qpos] / np_ttm[qpos], np.nan)
    pe_q = np.where((pe_q > 0) & (pe_q < 300), pe_q, np.nan)
    Q, N = pe_q.shape
    xs = np.nanmedian(pe_q, axis=1)
    xs = np.clip(np.nan_to_num(xs, nan=20.0), 12, 45)
    med = pd.DataFrame(pe_q).rolling(12, min_periods=8).median()
    fair = np.where(np.isfinite(med.values), med.values, xs[:, None])
    fair = np.clip(fair, 5, 60)
    T = len(dates)
    fair_d = np.full((T, N), np.nan, np.float32)
    # 只用「已经结束」的季度：避免把当季末才成立的 PE 中位数提前用到季初
    seg = np.searchsorted(qpos, np.arange(T), side="right") - 1
    ok = seg >= 0
    fair_d[ok] = fair[seg[ok]]
    fair_d[~np.isfinite(fair_d)] = 20.0
    log(f"fair_pe: quarters={Q}, xs_median={np.nanmedian(xs):.1f}, "
        f"coverage={np.isfinite(fair_d).mean():.2%}")
    return fair_d


# ---------------------------------------------------------------- 行业平均 PE（规格书 5.4 的锚）
def build_industry_pe(dates, symbols, mcap, np_ttm):
    """按申万一级行业计算「行业平均 PE」（中位数，抗极值），月度更新、PIT。

    规格书 5.4：合理 PE 以行业平均 PE 为基础再人工修正。2020-01 之前没有行业快照，
    用最早的快照回填（会引入分类前视，仅用于扩展区间的稳健性检验，报告中标注）。
    """
    parts = sorted(glob.glob(os.path.join(LAKE, "industry_members", "**", "*.parquet"), recursive=True))
    frames = []
    for p in parts:
        t = pq.read_table(p, columns=["symbol", "as_of_date", "classification_system", "l1_code"]).to_pandas()
        t = t[t["classification_system"] == "sw"]
        if len(t):
            frames.append(t)
    sw = pd.concat(frames, ignore_index=True)
    sw["as_of_date"] = pd.to_datetime(sw["as_of_date"])
    sw = sw.dropna(subset=["l1_code"]).drop_duplicates(["symbol", "as_of_date"], keep="last")
    first_snap = sw["as_of_date"].min()
    log(f"industry: {sw['symbol'].nunique()} symbols, {sw['l1_code'].nunique()} L1, "
        f"{first_snap.date()}~{sw['as_of_date'].max().date()}")

    T, N = len(dates), len(symbols)
    month_end = pd.Series(dates).groupby([dates.year, dates.month]).last()
    me_idx = np.array([dates.get_loc(d) for d in month_end.values])

    vals = np.full((len(me_idx), N), np.nan, np.float32)
    xs = np.full(len(me_idx), np.nan)
    n_backfill = 0
    for k, i in enumerate(me_idx):
        cutoff = dates[i]
        snap = sw[sw["as_of_date"] <= cutoff]
        if len(snap):
            last = snap[snap["as_of_date"] == snap["as_of_date"].max()]
        else:  # 2020 前：用最早快照回填
            last = sw[sw["as_of_date"] == first_snap]
            n_backfill += 1
        code_map = dict(zip(last["symbol"], last["l1_code"]))
        codes = np.array([code_map.get(s, None) for s in symbols], dtype=object)
        pe = np.where(np_ttm[i] > 0, mcap[i] / np_ttm[i], np.nan)
        pe = np.where((pe > 0) & (pe < 500), pe, np.nan)
        xs[k] = np.nanmedian(pe)
        for c in pd.unique(codes[~pd.isna(codes)]):
            m = codes == c
            v = pe[m]
            v = v[np.isfinite(v)]
            if len(v) >= 5:
                vals[k, m] = np.median(v)
    # 行业缺失 → 全市场中位数
    for k in range(len(me_idx)):
        miss = ~np.isfinite(vals[k])
        if miss.any():
            vals[k, miss] = xs[k] if np.isfinite(xs[k]) else 30.0
    seg = np.searchsorted(me_idx, np.arange(T), side="right") - 1
    fair = np.full((T, N), np.nan, np.float32)
    ok = seg >= 0
    fair[ok] = vals[seg[ok]]
    fair[~np.isfinite(fair)] = 30.0

    # 交易者口径：合理 PE 应是"跨周期判断"，不是行业当下的情绪。
    # 用行业 PE 的 36 个月中位数（不足 24 个月用现有值），避免牛市把合理价值抬上去。
    norm = pd.DataFrame(vals).rolling(36, min_periods=24).median().values
    norm = np.where(np.isfinite(norm), norm, vals)
    norm = np.where(np.isfinite(norm), norm, 30.0)
    fair_n = np.full((T, N), np.nan, np.float32)
    fair_n[ok] = norm[seg[ok]]
    fair_n[~np.isfinite(fair_n)] = 30.0

    log(f"industry_pe: months={len(me_idx)} backfilled_months={n_backfill} "
        f"median={np.nanmedian(fair):.1f} normalized_median={np.nanmedian(fair_n):.1f} "
        f"coverage={np.isfinite(fair).mean():.2%}")
    return fair, fair_n


# ---------------------------------------------------------------- 信号
def _roll(df, w, how="mean"):
    if how == "mean":
        return df.rolling(w, min_periods=w).mean()
    return df.rolling(w, min_periods=w).max()


def build_signals(dates, symbols, adj_close, adj_open, chunk=400):
    T, N = adj_close.shape
    sig_a = np.zeros((T, N), dtype=bool)
    sig_b = np.zeros((T, N), dtype=bool)
    sig_c = np.zeros((T, N), dtype=bool)
    for s0 in range(0, N, chunk):
        s1 = min(N, s0 + chunk)
        c = pd.DataFrame(adj_close[:, s0:s1])
        o = pd.DataFrame(adj_open[:, s0:s1])
        ma5 = _roll(c, 5)
        ma20 = _roll(c, 20)
        ma30 = _roll(c, 30)
        ma60 = _roll(c, 60)
        ma120 = _roll(c, 120)
        ma250 = _roll(c, 250)
        ret20 = c / c.shift(20) - 1
        high20 = _roll(c, 20, "max")
        dd20 = c / high20 - 1

        a = (
            (ma5 > 0) & (ma20 > 0) & (ma30 > 0) & (ma60 > 0) & (ma120 > 0) & (ma250 > 0)
            & (ma120 > ma250) & (ma250 > ma250.shift(20))
            & (ma30 > ma60) & (ma20 > ma30)
            & (c >= ma30 * 0.975) & (c <= ma20 * 1.04)
            & (ma5 < ma30) & (ma5 > ma5.shift(1))
            & (c > o)
            & (ret20 <= 0.25)
            & (dd20 >= -0.28) & (dd20 <= -0.03)
        ).fillna(False)
        sig_a[:, s0:s1] = (a & ~a.shift(1).fillna(False)).values

        b = (
            (c > ma250) & (ma20 > ma60)
            & (c < ma20 * 0.98) & (c > ma20 * 0.90)
            & (ma5 > ma5.shift(1))
            & (c > o)
        ).fillna(False)
        sig_b[:, s0:s1] = (b & ~b.shift(1).fillna(False)).values

        # C：突破（收盘创 60 日新高 + 长期趋势向上）—— 与 A/B 不同类的买点
        hi60 = c.rolling(60, min_periods=60).max().shift(1)
        cc = (
            (c > hi60) & (ma250 > 0) & (ma250 > ma250.shift(20)) & (c > ma250)
        ).fillna(False)
        sig_c[:, s0:s1] = (cc & ~cc.shift(1).fillna(False)).values
        if (s0 // chunk) % 3 == 0:
            log(f"  signals {s1}/{N}")
    log(f"sig_a hits={int(sig_a.sum())} sig_b hits={int(sig_b.sum())} sig_c hits={int(sig_c.sum())}")
    return sig_a, sig_b, sig_c


# ---------------------------------------------------------------- 交易域 / ST
def build_universe(dates, symbols, adj_close, amount, np_ttm, shares, mcap):
    T, N = adj_close.shape
    valid = np.isfinite(adj_close) & np.isfinite(amount)
    cnt = np.cumsum(valid, axis=0)
    age_ok = cnt >= 250
    amt20 = pd.DataFrame(np.where(valid, amount, np.nan)).rolling(20, min_periods=15).median().values
    liq = np.nan_to_num(amt20, nan=0.0) > 2e7
    px_ok = adj_close > 1.5
    prof = np_ttm > 0
    sh_ok = shares > 0
    uni = valid & age_ok & liq & px_ok & prof & sh_ok

    parts = sorted(glob.glob(os.path.join(LAKE, "trading_status", "**", "*.parquet"), recursive=True))
    frames = []
    for p in parts:
        try:
            frames.append(pq.read_table(p, columns=["symbol", "trade_date", "risk_warning"]).to_pandas())
        except Exception:
            continue
    st = np.zeros((T, N), dtype=bool)
    if frames:
        stdf = pd.concat(frames, ignore_index=True)
        stdf["trade_date"] = pd.to_datetime(stdf["trade_date"], errors="coerce")
        stdf = stdf.dropna(subset=["trade_date"])
        stdf = stdf[stdf["symbol"].isin(symbols)]
        stdf["ym"] = stdf["trade_date"].dt.to_period("M")
        snap = stdf.groupby(["ym", "symbol"])["risk_warning"].last().unstack()
        snap = snap.reindex(columns=symbols)
        snap.index = snap.index.to_timestamp(how="end")
        snap = snap.ffill().reindex(dates, method="ffill")
        st = np.nan_to_num(snap.values.astype(float), nan=0.0).astype(bool)
    uni = uni & ~st
    log(f"universe: avg/day={uni.sum(axis=1).mean():.0f}, "
        f"min={uni.sum(axis=1).min()}, max={uni.sum(axis=1).max()}, ST rows={int(st.sum())}")
    return uni, st


def main():
    dates, symbols, adj_close, adj_open, close_raw, amount = load_prices()
    shares = build_shares(dates, symbols)
    mcap = close_raw * shares
    mcap[~np.isfinite(mcap)] = np.nan
    np_ttm, growth, roe_p = build_fin_panels(dates, symbols)
    fair_pe = build_fair_pe(dates, mcap, np_ttm)
    fair_cap = (np_ttm * (1.0 + growth) * fair_pe).astype(np.float32)
    # 规格书 5.4/5.5 口径：行业平均 PE 为锚，预测年度可选（1 年 / 2 年）
    fair_pe_ind, fair_pe_norm = build_industry_pe(dates, symbols, mcap, np_ttm)
    fair_cap_ind_y1 = (np_ttm * (1.0 + growth) * fair_pe_ind).astype(np.float32)
    fair_cap_ind_y2 = (np_ttm * (1.0 + growth) ** 2 * fair_pe_ind).astype(np.float32)
    fair_cap_norm_y1 = (np_ttm * (1.0 + growth) * fair_pe_norm).astype(np.float32)
    fair_cap_norm_y2 = (np_ttm * (1.0 + growth) ** 2 * fair_pe_norm).astype(np.float32)
    uni, st = build_universe(dates, symbols, adj_close, amount, np_ttm, shares, mcap)
    sig_a, sig_b, sig_c = build_signals(dates, symbols, adj_close, adj_open)

    np.savez_compressed(
        os.path.join(OUT, "panels.npz"),
        dates=dates.strftime("%Y%m%d").values.astype("int64"),
        symbols=np.array(symbols),
        adj_close=adj_close.astype(np.float32),
        adj_open=adj_open.astype(np.float32),
        close_raw=close_raw.astype(np.float32),
        amount=amount.astype(np.float32),
        mcap=mcap.astype(np.float32),
        shares=shares,
        np_ttm=np_ttm,
        growth=growth,
        roe=roe_p,
        fair_pe=fair_pe,
        fair_pe_ind=fair_pe_ind,
        fair_pe_norm=fair_pe_norm,
        fair_cap=fair_cap,
        fair_cap_ind_y1=fair_cap_ind_y1,
        fair_cap_ind_y2=fair_cap_ind_y2,
        fair_cap_norm_y1=fair_cap_norm_y1,
        fair_cap_norm_y2=fair_cap_norm_y2,
        universe=uni,
        sig_a=sig_a,
        sig_b=sig_b,
        sig_c=sig_c,
    )
    meta = {
        "start": str(dates[0].date()),
        "end": str(dates[-1].date()),
        "days": len(dates),
        "symbols": len(symbols),
        "universe_avg": int(uni.sum(axis=1).mean()),
        "sig_a": int(sig_a.sum()),
        "sig_b": int(sig_b.sum()),
        "sig_c": int(sig_c.sum()),
        "np_ttm_coverage": float(np.isfinite(np_ttm).mean()),
        "fair_cap_coverage": float(np.isfinite(fair_cap).mean()),
        "fair_pe_ind_median": float(np.nanmedian(fair_pe_ind)),
        "fair_pe_norm_median": float(np.nanmedian(fair_pe_norm)),
    }
    with open(os.path.join(OUT, "meta.json"), "w", encoding="utf-8") as f:
        json.dump(meta, f, ensure_ascii=False, indent=2)
    log("saved", meta)


if __name__ == "__main__":
    main()

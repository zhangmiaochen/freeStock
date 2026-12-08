"""规格书 V1.0 的交易规则模拟器（测试用，不改动系统代码）。

落实的强制规则：
  R003 股价 > 合理价值不买（cfg.safety 控制 0.9 参考价）
  R004/R008 每次加层必须有新的买入信号（rising edge），不按跌幅补仓
  R005 单股最多 3 层
  R006/R007 账户 10 层、每层 10%
  R009 每次买入独立设置波段目标
  R010 分批卖出（目标价触发后 2 个交易日内分两笔）
  R013~R015 合理价值上方启动观察期，跌破取消，再次站上重新计时
  R018 逻辑失效退出 —— 回测中无法人工确认，用可选止损/退市处理替代
"""
import numpy as np
import pandas as pd

ANN = 244


def load_panels(path):
    z = np.load(path, allow_pickle=True)
    return {
        "dates": pd.to_datetime(z["dates"].astype(str), format="%Y%m%d"),
        "symbols": pd.Index(z["symbols"]),
        "adj_close": z["adj_close"],
        "adj_open": z["adj_open"],
        "mcap": z["mcap"],
        "fair_cap": z["fair_cap"],
        "universe": z["universe"],
        "sig_a": z["sig_a"],
        "sig_b": z["sig_b"],
        "sig_c": z["sig_c"] if "sig_c" in z.files else z["sig_b"],
        "fair_cap_ind_y1": z["fair_cap_ind_y1"] if "fair_cap_ind_y1" in z.files else z["fair_cap"],
        "fair_cap_ind_y2": z["fair_cap_ind_y2"] if "fair_cap_ind_y2" in z.files else z["fair_cap"],
        "fair_cap_norm_y1": z["fair_cap_norm_y1"] if "fair_cap_norm_y1" in z.files else z["fair_cap"],
        "fair_cap_norm_y2": z["fair_cap_norm_y2"] if "fair_cap_norm_y2" in z.files else z["fair_cap"],
        "amount": z["amount"],
        "roe": z["roe"] if "roe" in z.files else None,
    }


def _target_of(cfg, i, j, cost, C):
    """按配置计算本笔波段目标价。

    规格书没有规定目标算法（Q003 待确认），这里提供四种代理：
      pct   固定百分比（默认 15%）
      high  前高压力位（60 日内最高收盘，要求高于成本 8%；否则退 120 日；再否则 +20%）
      atr   成本 + k 倍 20 日均绝对日波动（技术目标的粗代理）
    """
    mode = cfg.get("target_mode", "pct")
    if mode == "pct":
        return cost * (1 + cfg.get("target_pct", 0.15))
    if mode == "high":
        for win in (cfg.get("target_window", 60), 120):
            lo = max(0, i - win + 1)
            hi = np.nanmax(C[lo:i + 1, j])
            if np.isfinite(hi) and hi > cost * 1.08:
                return float(hi)
        return cost * 1.20
    if mode == "atr":
        lo = max(1, i - 19)
        seg = C[lo - 1:i + 1, j]
        d = np.abs(np.diff(seg))
        atr = np.nanmean(d) if np.isfinite(d).any() else cost * 0.02
        return cost + cfg.get("target_atr", 5) * atr
    return cost * (1 + cfg.get("target_pct", 0.15))


class Sim:
    def __init__(self, P, cfg):
        self.P = P
        self.cfg = cfg
        self.N = len(P["symbols"])
        self.i0 = int(np.searchsorted(P["dates"].values, np.datetime64(cfg["start"])))
        self.i1 = int(np.searchsorted(P["dates"].values, np.datetime64(cfg["end"]), side="right")) - 1

    def run(self):
        P, cfg = self.P, self.cfg
        C, O = P["adj_close"], P["adj_open"]
        MC = P["mcap"]
        # 估值口径：ind_y1 / ind_y2（规格书：行业平均 PE + 预测年度可选）/ own（旧代理）
        vmode = cfg.get("valuation", "own")
        if vmode == "ind_y1":
            FC = P["fair_cap_ind_y1"]
        elif vmode == "ind_y2":
            FC = P["fair_cap_ind_y2"]
        elif vmode == "norm_y1":
            FC = P["fair_cap_norm_y1"]
        elif vmode == "norm_y2":
            FC = P["fair_cap_norm_y2"]
        else:
            FC = P["fair_cap"]
        if cfg.get("fair_pe_mult") and cfg["fair_pe_mult"] != 1.0:
            FC = FC * np.float32(cfg["fair_pe_mult"])  # 模拟"合理 PE 人工修正"
        UNI = P["universe"]
        sig_key = {"a": "sig_a", "b": "sig_b", "c": "sig_c"}.get(cfg.get("signal", "a"), "sig_a")
        SIG = P[sig_key]
        dates = P["dates"]

        cap0 = cfg.get("capital", 1_000_000.0)
        cash = cap0
        layer_fixed = cap0 / cfg.get("total_layers", 10)
        pos = {}
        pending = []
        trades, buys = [], []
        eq_hist = np.full(len(dates), np.nan)
        inv_hist = np.full(len(dates), np.nan)
        lay_hist = np.full(len(dates), np.nan)
        npos_hist = np.full(len(dates), np.nan)

        sell_comm = 0.0003 + 0.0005
        buy_comm = 0.0003
        slip = 0.001

        def all_prices(j, i):
            p = C[i, j]
            return p

        for i in range(self.i0, self.i1 + 1):
            px = C[i]

            # ---------------- 1) 开盘执行挂单 ----------------
            keep = []
            for od in pending:
                if od["i"] > i:
                    keep.append(od)
                    continue
                j = od["j"]
                op = O[i, j]
                if not np.isfinite(op) or op <= 0:
                    od["i"] = i + 1
                    od["retry"] = od.get("retry", 0) + 1
                    if od["retry"] <= 5:
                        keep.append(od)
                    continue
                if od["side"] == "buy":
                    budget = min(od["budget"], cash * 0.995)
                    qty = int(budget / (op * (1 + slip) * (1 + buy_comm)) // 100 * 100)
                    if qty <= 0:
                        continue
                    cost_px = op * (1 + slip) * (1 + buy_comm)
                    amt = qty * cost_px
                    if amt > cash:
                        continue
                    cash -= amt
                    st = pos.setdefault(j, {"lots": [], "obs": 0, "last_px": op, "dead": 0})
                    lot = {"shares": qty, "cost": cost_px,
                           "target": _target_of(cfg, i, j, cost_px, C),
                           "half": False, "buy_i": i, "buy_date": dates[i]}
                    st["lots"].append(lot)
                    buys.append({"date": dates[i], "j": j, "symbol": P["symbols"][j],
                                 "qty": qty, "price": op, "amount": amt,
                                 "reason": od["reason"], "layer": len(st["lots"])})
                else:
                    lot = od.get("lotref")
                    if lot is None or lot["shares"] <= 0:
                        continue
                    qty = od.get("qty") or lot["shares"]
                    qty = min(qty, lot["shares"])
                    if qty <= 0:
                        continue
                    sell_px = op * (1 - slip)
                    proceeds = qty * sell_px * (1 - sell_comm)
                    cash += proceeds
                    pnl = qty * (sell_px * (1 - sell_comm) - lot["cost"])
                    trades.append({
                        "date": dates[i], "j": j, "symbol": P["symbols"][j], "qty": qty,
                        "price": op, "proceeds": proceeds, "pnl": pnl,
                        "ret": sell_px * (1 - sell_comm) / lot["cost"] - 1,
                        "hold_days": i - lot["buy_i"], "reason": od["reason"],
                        "buy_date": lot["buy_date"], "buy_i": lot["buy_i"],
                    })
                    lot["shares"] -= qty
                    if lot["shares"] <= 0:
                        try:
                            st = pos.get(j)
                            if st and lot in st["lots"]:
                                st["lots"].remove(lot)
                            if st is not None and not st["lots"]:
                                pos.pop(j, None)
                        except ValueError:
                            pass
                continue
            pending = keep

            # ---------------- 2) 收盘估值 ----------------
            inv = 0.0
            for j, st in pos.items():
                p = px[j]
                if np.isfinite(p):
                    st["last_px"] = p
                    st["dead"] = 0
                else:
                    st["dead"] = st.get("dead", 0) + 1
                inv += sum(l["shares"] for l in st["lots"]) * st["last_px"]
            eq_hist[i] = cash + inv
            inv_hist[i] = inv
            lay_hist[i] = sum(len(st["lots"]) for st in pos.values())
            npos_hist[i] = len(pos)

            if i >= self.i1:
                break

            # ---------------- 3) 收盘决策 ----------------
            # 3a 退市/长期停牌
            for j in list(pos.keys()):
                st = pos[j]
                if st.get("dead", 0) >= 60 and st["lots"]:
                    for lot in list(st["lots"]):
                        pending.append({"i": i + 1, "j": j, "side": "sell",
                                        "qty": lot["shares"], "lotref": lot, "reason": "退市"})
                    st["dead"] = 0

            # 3b 卖出规则
            for j, st in list(pos.items()):
                c = px[j]
                if not np.isfinite(c):
                    continue
                fcv, mcv = FC[i, j], MC[i, j]
                above = bool(np.isfinite(fcv) and np.isfinite(mcv) and fcv > 0 and mcv > fcv)
                st["obs"] = st.get("obs", 0) + 1 if above else 0
                has_sell = any(o["j"] == j and o["side"] == "sell" for o in pending)
                if cfg.get("sell_on_fair", True) and st["obs"] >= cfg.get("obs_days", 2) and not has_sell:
                    # 规格书 9.6/10.3：观察期结束按规则分批卖出（50% 次日、50% 第 3 日）
                    for lot in list(st["lots"]):
                        half = int(lot["shares"] / 2 // 100 * 100) or lot["shares"]
                        pending.append({"i": i + 1, "j": j, "side": "sell", "qty": half,
                                        "lotref": lot, "reason": "合理价值观察期"})
                        if lot["shares"] - half > 0:
                            pending.append({"i": i + 2, "j": j, "side": "sell",
                                            "qty": lot["shares"] - half,
                                            "lotref": lot, "reason": "合理价值观察期-次日"})
                    st["obs"] = 0
                    continue
                for lot in list(st["lots"]):
                    if any(o["j"] == j and o.get("lotref") is lot for o in pending):
                        continue
                    if cfg.get("stop_loss") and c < lot["cost"] * (1 - cfg["stop_loss"]):
                        pending.append({"i": i + 1, "j": j, "side": "sell", "qty": lot["shares"],
                                        "lotref": lot, "reason": "止损"})
                        continue
                    if c >= lot["target"]:
                        if not lot.get("half"):
                            lot["half"] = True
                            half = int(lot["shares"] / 2 // 100 * 100) or lot["shares"]
                            pending.append({"i": i + 1, "j": j, "side": "sell", "qty": half,
                                            "lotref": lot, "reason": "波段目标"})
                            pending.append({"i": i + 2, "j": j, "side": "sell",
                                            "qty": lot["shares"] - half,
                                            "lotref": lot, "reason": "波段目标-次日"})
                    elif cfg.get("spike_rule") and i > 0 and np.isfinite(C[i - 1, j]) and C[i - 1, j] > 0:
                        r = c / C[i - 1, j] - 1
                        if r >= 0.195 and not lot.get("half"):
                            lot["half"] = True
                            pending.append({"i": i + 1, "j": j, "side": "sell",
                                            "qty": lot["shares"], "lotref": lot, "reason": "单日+20%"})
                        elif r >= 0.098 and not lot.get("spiked"):
                            lot["spiked"] = True
                            third = int(lot["shares"] / 3 // 100 * 100) or lot["shares"]
                            pending.append({"i": i + 1, "j": j, "side": "sell",
                                            "qty": third, "lotref": lot, "reason": "单日+10%"})

            # 3c 资金层
            used = sum(len(st["lots"]) for st in pos.values())
            pending_buy = sum(1 for o in pending if o["side"] == "buy")
            free = cfg.get("total_layers", 10) - used - pending_buy
            if free <= 0:
                continue

            # 3d 买入候选
            # R004：引擎内部强制"上升沿"，不依赖外部是否已做边沿检测（幂等）
            if i > self.i0:
                sig_edge = SIG[i] & ~SIG[i - 1]
            else:
                sig_edge = SIG[i] & ~SIG[max(i - 1, 0)]
            if cfg.get("new_signal", True):
                uni = UNI[i] & sig_edge
            else:
                # 对照实验：首次建仓仍按信号，但后续加层不看信号（按浮亏补仓）
                held = np.zeros(self.N, dtype=bool)
                for jj in pos:
                    held[jj] = True
                uni = UNI[i] & (sig_edge | held)
            if cfg.get("require_fair", True):
                # 规格书 5.6：硬约束是「股价 ≤ 合理价值」；safety<1 才叠加参考价折扣
                gate = cfg.get("safety", 1.0)
                with np.errstate(invalid="ignore"):
                    uni = uni & (FC[i] > 0) & (MC[i] <= gate * FC[i])
            if cfg.get("min_roe") and P.get("roe") is not None:
                uni = uni & (np.nan_to_num(P["roe"][i], nan=-999) >= cfg["min_roe"])
            cand = np.flatnonzero(uni)
            if cand.size == 0:
                continue
            maxps = cfg.get("max_layers_per_stock", 3)
            cand = [j for j in cand if len(pos.get(j, {}).get("lots", [])) < maxps]
            cand = [j for j in cand if not any(o["j"] == j and o["side"] == "buy" for o in pending)]
            if cfg.get("avg_down"):
                # 已持仓的只在浮亏达到阈值时补仓，且不参与新开仓
                keep = []
                for j in cand:
                    if j not in pos:
                        keep.append(j)
                        continue
                    cost = (sum(l["cost"] * l["shares"] for l in pos[j]["lots"]) /
                            sum(l["shares"] for l in pos[j]["lots"]))
                    if px[j] < cost * (1 - cfg["avg_down"]) and not any(
                            o["j"] == j and o["side"] == "sell" for o in pending):
                        keep.append(j)
                cand = keep
            if not cand:
                continue
            with np.errstate(invalid="ignore", divide="ignore"):
                margin = np.where(MC[i, cand] > 0, FC[i, cand] / MC[i, cand], 0)
            order = np.argsort(-margin)
            cand = [cand[k] for k in order]

            n_new = min(free, len(cand))
            if cfg.get("max_stocks"):
                n_new = min(n_new, max(0, cfg["max_stocks"] - len(pos)))
            if cfg.get("one_per_day"):
                n_new = min(n_new, 1)
            for j in cand[:n_new]:
                if cfg.get("layer_mode") == "dynamic":
                    layer_cash = (cash + inv) / cfg.get("total_layers", 10)
                else:
                    layer_cash = layer_fixed
                if cash < layer_cash * 0.6:
                    break
                pending.append({"i": i + 1, "j": j, "side": "buy",
                                "budget": min(layer_cash, cash), "reason": "新买入信号"})

        eq = pd.Series(eq_hist[self.i0:self.i1 + 1], index=dates[self.i0:self.i1 + 1])
        inv = pd.Series(inv_hist[self.i0:self.i1 + 1], index=dates[self.i0:self.i1 + 1])
        eq = eq.ffill().bfill()
        return {"equity": eq, "invested": inv, "trades": pd.DataFrame(trades),
                "buys": pd.DataFrame(buys), "cash": cash,
                "layers": pd.Series(lay_hist[self.i0:self.i1 + 1], index=dates[self.i0:self.i1 + 1]),
                "npos": pd.Series(npos_hist[self.i0:self.i1 + 1], index=dates[self.i0:self.i1 + 1])}


def stats(res):
    eq = res["equity"]
    r = eq.pct_change().dropna()
    n = len(eq)
    cagr = (eq.iloc[-1] / eq.iloc[0]) ** (ANN / max(n - 1, 1)) - 1
    vol = r.std() * np.sqrt(ANN)
    sharpe = (r.mean() * ANN - 0.02) / vol if vol > 0 else 0
    dd = (eq / eq.cummax() - 1)
    mdd = dd.min()
    tr = res["trades"]
    out = {
        "start": str(eq.index[0].date()), "end": str(eq.index[-1].date()),
        "years": round((eq.index[-1] - eq.index[0]).days / 365.25, 2),
        "total_return": eq.iloc[-1] / eq.iloc[0] - 1, "cagr": cagr, "vol": vol,
        "sharpe": sharpe, "max_dd": mdd,
        "calmar": cagr / abs(mdd) if mdd < 0 else np.nan,
        "final_equity": float(eq.iloc[-1]),
        "avg_exposure": float((res["invested"] / eq).mean()),
        "n_buys": len(res["buys"]), "n_sells": len(tr),
    }
    if len(tr):
        closed = tr.groupby(["symbol", "buy_date"]).agg(
            pnl=("pnl", "sum"), ret=("ret", "mean"), hold=("hold_days", "max")).reset_index()
        wins, losses = closed[closed.pnl > 0], closed[closed.pnl <= 0]
        out.update({
            "round_trips": int(len(closed)),
            "win_rate": len(wins) / len(closed),
            "avg_win": float(wins.ret.mean()) if len(wins) else 0.0,
            "avg_loss": float(losses.ret.mean()) if len(losses) else 0.0,
            "profit_factor": float(wins.pnl.sum() / abs(losses.pnl.sum()))
            if len(losses) and losses.pnl.sum() != 0 else np.nan,
            "avg_hold_days": float(closed.hold.mean()),
            "median_hold_days": float(closed.hold.median()),
            "total_pnl": float(tr.pnl.sum()),
        })
    return out

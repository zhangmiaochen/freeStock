import engine, pandas as pd
P=engine.load_panels("cache/panels.npz")
base=dict(start="2020-02-01",end="2026-10-29",capital=1e6,total_layers=10,max_layers_per_stock=3,
          safety=1.0,layer_mode="dynamic",require_fair=True,new_signal=True,sell_on_fair=True,
          valuation="ind_y1",signal="a",target_mode="atr",target_atr=6,obs_days=1)
cases=[("严格基准",{}),
       ("去掉估值硬约束",{"require_fair":False}),
       ("跌8%补仓(不要新信号)",{"new_signal":False,"avg_down":0.08}),
       ("-15%止损(规格外)",{"stop_loss":0.15}),
       ("取消单股3层上限",{"max_layers_per_stock":10}),
       ("买入价≤0.9×合理价值",{"safety":0.9}),
       ("固定10万/层",{"layer_mode":"fixed"}),
       ("不设波段目标",{"target_mode":"pct","target_pct":9.99})]
rows=[]
for n,kw in cases:
    c=dict(base); c.update(kw); r=engine.Sim(P,c).run(); s=engine.stats(r)
    rows.append({"对照":n,"年化":round(s["cagr"],4),"最大回撤":round(s["max_dd"],4),"Sharpe":round(s["sharpe"],3),
                 "平均仓位":round(s["avg_exposure"],3),"买入":s.get("n_buys",0),"批次":s.get("round_trips",0),
                 "胜率":round(s.get("win_rate",0),3)})
    print(f"{n:24s} CAGR={s['cagr']*100:6.2f}% DD={s['max_dd']*100:6.1f}% Sharpe={s['sharpe']:.2f} 买入={s.get('n_buys',0)}")
df=pd.DataFrame(rows); df.to_csv("results/strict_ablation.csv",index=False,encoding="utf-8-sig")
print(df.to_string(index=False))

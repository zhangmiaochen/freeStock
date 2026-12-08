import engine, pandas as pd
P=engine.load_panels("cache/panels.npz")
base=dict(start="2020-02-01",end="2026-10-29",capital=1e6,total_layers=10,max_layers_per_stock=3,
          safety=1.0,layer_mode="dynamic",require_fair=True,new_signal=True,sell_on_fair=True,
          valuation="ind_y1",signal="a",target_mode="atr",target_atr=6,obs_days=1)
rows=[]
for m in [0.8,0.9,1.0,1.1,1.2]:
    c=dict(base); c["fair_pe_mult"]=m
    r=engine.Sim(P,c).run(); s=engine.stats(r)
    rows.append({"PE修正因子":m,"年化":round(s["cagr"],4),"最大回撤":round(s["max_dd"],4),"Sharpe":round(s["sharpe"],3),"买入":s.get("n_buys",0)})
    print(f"PE×{m}: CAGR={s['cagr']*100:6.2f}% DD={s['max_dd']*100:6.1f}% Sharpe={s['sharpe']:.2f} 买入={s.get('n_buys',0)}")
pd.DataFrame(rows).to_csv("results/strict_pe_mult.csv",index=False,encoding="utf-8-sig")

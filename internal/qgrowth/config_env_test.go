package qgrowth

import "testing"

func TestConfigFromEnvOverrides(t *testing.T) {
	t.Setenv("FREESTOCK_QG_N", "5")
	t.Setenv("FREESTOCK_QG_BEAR_EXPO", "0")
	t.Setenv("FREESTOCK_QG_TREND_MA", "120")
	c := ConfigFromEnv()
	if c.N != 5 || c.BearExposure != 0 || c.TrendMA != 120 {
		t.Fatalf("覆盖失败：%+v", c)
	}
	if c.MinROE != DefaultConfig().MinROE {
		t.Errorf("未覆盖项应保持默认：%+v", c)
	}
}

func TestConfigFromEnvIgnoresInvalid(t *testing.T) {
	t.Setenv("FREESTOCK_QG_N", "999")
	t.Setenv("FREESTOCK_QG_BEAR_EXPO", "abc")
	t.Setenv("FREESTOCK_QG_PULLBACK_HI", "5") // 正数非法（回撤应为负）
	c := ConfigFromEnv()
	def := DefaultConfig()
	if c.N != def.N || c.BearExposure != def.BearExposure || c.PullbackHi != def.PullbackHi {
		t.Fatalf("非法值应回退默认：%+v", c)
	}
}

func TestConfigDescribe(t *testing.T) {
	line := DefaultConfig().Describe()
	if line == "" {
		t.Fatal("Describe 不应为空")
	}
	t.Logf("默认参数：%s", line)
}

package contract

import "testing"

func TestValidSpecialtyTag(t *testing.T) {
	good := []string{"设备点检", "振动监测", "故障诊断", "售后客服", "应用开发", "时间管理", "Quality Control", "轴承检查"}
	for _, tag := range good {
		if !ValidSpecialtyTag(tag) {
			t.Errorf("合格标签被误拒：%q", tag)
		}
	}
	bad := []string{
		"设备震动超过5毫米每秒时",
		"应停机检查轴承和地脚螺栓",
		"排除异常后再启动",
		"联轴器对中偏差导致设备异响",
		"a", "这是一个非常长的专业领域描述标签", "设备/运维", "v2.0",
	}
	for _, tag := range bad {
		if ValidSpecialtyTag(tag) {
			t.Errorf("伪标签被放过：%q", tag)
		}
	}
}

func TestAgentLabelSpecialty(t *testing.T) {
	cases := map[string]string{
		"设备点检助手":            "设备点检",
		"售后客服智能助手":          "售后客服",
		"未命名 · 12/21 14:11": "",
		"":                  "",
	}
	for in, want := range cases {
		if got := AgentLabelSpecialty(in); got != want {
			t.Errorf("AgentLabelSpecialty(%q)=%q，want %q", in, got, want)
		}
	}
}

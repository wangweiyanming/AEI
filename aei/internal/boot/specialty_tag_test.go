package boot

import (
	"reflect"
	"testing"
)

func TestParseSpecialtyTagsRejectsSentenceFragments(t *testing.T) {
	in := `{"tags":["设备震动超过5毫米每秒时","应停机检查轴承和地脚螺栓","排除异常后再启动","设备点检","振动监测","故障排查"]}`
	got, err := parseSpecialtyTags(in)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	want := []string{"设备点检", "振动监测", "故障排查"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("标签过滤不符：got=%v want=%v", got, want)
	}
}

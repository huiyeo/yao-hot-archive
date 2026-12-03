package clock

import (
	"testing"
	"time"
)

// 容器镜像里没有系统时区数据库，这个包必须自带 tzdata 才能解析成 IANA 时区。
// loadShanghai 的回退分支返回固定偏移的 "CST"，一旦走到回退，日报的 08:00 窗口与
// 日志时间戳就与 Asia/Shanghai 脱钩。
func TestShanghaiLocationResolvesIANAZone(t *testing.T) {
	if got := ShanghaiLocation.String(); got != "Asia/Shanghai" {
		t.Fatalf("ShanghaiLocation = %q, want %q", got, "Asia/Shanghai")
	}

	utc := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if hour := utc.In(ShanghaiLocation).Hour(); hour != 8 {
		t.Fatalf("00:00 UTC 在上海时区应是 08:00，实际 %02d:00", hour)
	}
}

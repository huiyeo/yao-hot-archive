package domain

import (
	"testing"
	"time"
)

// 过期资料的判定必须只由「采集时间 + 72 小时」与已标记状态决定，
// 因为付费调用前的那次复核直接依赖这个函数。
func TestMaterialIsExpiredAt(t *testing.T) {
	collected := time.Date(2026, 12, 27, 10, 0, 0, 0, clockForTest())
	marked := collected.Add(24 * time.Hour)

	cases := []struct {
		name string
		m    Material
		now  time.Time
		want bool
	}{
		{"窗口内", Material{CollectedAt: collected}, collected.Add(MaterialExpiryAge), false},
		{"刚过窗口", Material{CollectedAt: collected}, collected.Add(MaterialExpiryAge + time.Second), true},
		{"已标记", Material{CollectedAt: collected, ExpiredAt: &marked}, collected.Add(time.Hour), true},
		{"采集时间缺失", Material{}, collected.Add(1000 * time.Hour), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.m.IsExpiredAt(tc.now); got != tc.want {
				t.Fatalf("IsExpiredAt = %v, want %v", got, tc.want)
			}
		})
	}
}

func clockForTest() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.UTC
	}
	return loc
}

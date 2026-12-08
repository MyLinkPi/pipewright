package httpapi

import "testing"

// TestDBBValidDumpSuffix 云端直拉恢复的对象键后缀门禁:引擎匹配 + 压缩后缀。
func TestDBBValidDumpSuffix(t *testing.T) {
	cases := []struct {
		kind, key string
		want      bool
	}{
		{"mysql", "db-backups/m1/a.sql", true},
		{"mysql", "db-backups/m1/a.sql.gz", true},
		{"mysql", "db-backups/m1/a.sql.zst", true},
		{"postgres", "db-backups/p1/a.sql.gz", true},
		{"redis", "db-backups/r1/a.rdb", true},
		{"redis", "db-backups/r1/a.rdb.gz", true},
		{"redis", "db-backups/r1/a.rdb.zst", true},
		// 引擎错配拒绝。
		{"mysql", "db-backups/r1/a.rdb", false},
		{"mysql", "db-backups/r1/a.rdb.gz", false},
		{"redis", "db-backups/m1/a.sql.zst", false},
		// 无关后缀拒绝。
		{"mysql", "db-backups/m1/a.zip", false},
		{"mysql", "db-backups/m1/a.sql.bz2", false},
	}
	for _, c := range cases {
		if got := dbbValidDumpSuffix(c.kind, c.key); got != c.want {
			t.Fatalf("dbbValidDumpSuffix(%s,%s) = %v, want %v", c.kind, c.key, got, c.want)
		}
	}
}

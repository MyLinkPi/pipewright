package dbadmin

import "testing"

func TestPlainIdent(t *testing.T) {
	for _, ok := range []string{"utf8mb4", "utf8mb4_0900_ai_ci", "C", "a1_b2"} {
		if !plainIdent(ok) {
			t.Errorf("plainIdent(%q) = false, want true", ok)
		}
	}
	// 任何非字母/数字/下划线的字符都拒绝(属性名要拼进 DDL,不接受引号、空格、分号等)。
	for _, bad := range []string{"", "utf8mb4 collate x", "a'b", "a;b", "a`b", "中文", "a\nb", "a b"} {
		if plainIdent(bad) {
			t.Errorf("plainIdent(%q) = true, want false", bad)
		}
	}
}

func TestPGStringLit(t *testing.T) {
	if got, want := pgStringLit("English_United States.1252"), `'English_United States.1252'`; got != want {
		t.Errorf("pgStringLit = %s, want %s", got, want)
	}
	if got, want := pgStringLit("it's"), `'it''s'`; got != want {
		t.Errorf("pgStringLit = %s, want %s", got, want)
	}
}

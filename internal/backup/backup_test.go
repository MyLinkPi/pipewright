package backup

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/store"
)

// newTestStore 打开临时 SQLite 库(应用全部内嵌迁移,含 platform_backup_*)。
func newTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "pipewright.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, dir
}

func newTestService(t *testing.T, dir string, st *store.Store) *Service {
	t.Helper()
	return New(st.DB, Options{
		Driver:  "sqlite",
		DataDir: dir,
		DBPath:  filepath.Join(dir, "pipewright.db"),
	})
}

// waitForBackup 轮询等备份终态(异步执行)。
func waitForBackup(t *testing.T, svc *Service, id string) Record {
	t.Helper()
	deadline := waitFor(50, func() bool {
		rec, err := svc.Get(context.Background(), id)
		return err == nil && (rec.Status == "completed" || rec.Status == "failed")
	})
	rec, err := svc.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get record: %v", err)
	}
	if rec.Status != "completed" {
		t.Fatalf("backup did not complete: status=%s error=%s", rec.Status, rec.Error)
	}
	_ = deadline
	return *rec
}

func waitFor(steps int, cond func() bool) bool {
	for i := 0; i < steps; i++ {
		if cond() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return cond()
}

func TestBackupRoundtripAndRestore(t *testing.T) {
	st, dir := newTestStore(t)
	svc := newTestService(t, dir, st)

	// 造一点业务数据(自定义表 + 数据,验证快照内容完整)。
	if _, err := st.DB.Exec(`CREATE TABLE marker (id INTEGER PRIMARY KEY, note TEXT)`); err != nil {
		t.Fatalf("create marker table: %v", err)
	}
	if _, err := st.DB.Exec(`INSERT INTO marker (note) VALUES ('hello-backup')`); err != nil {
		t.Fatalf("insert marker: %v", err)
	}

	rec0, err := svc.CreateBackup(context.Background(), CreateInput{Kind: "manual"})
	if err != nil {
		t.Fatalf("create backup: %v", err)
	}
	rec := waitForBackup(t, svc, rec0.ID)

	if rec.SizeBytes <= 0 || len(rec.Sha256) != 64 {
		t.Fatalf("unexpected record: %+v", rec)
	}
	archive := svc.ArchivePath(&rec)
	if _, err := os.Stat(archive); err != nil {
		t.Fatalf("archive missing: %v", err)
	}

	// 校验器应通过,且内容面正确。
	m, err := ValidateArchive(archive)
	if err != nil {
		t.Fatalf("validate archive: %v", err)
	}
	if !m.Contains.DB || m.DBDriver != "sqlite" {
		t.Fatalf("unexpected manifest: %+v", m)
	}

	// 破坏归档 → 校验必须失败。
	// 校验按**逻辑内容**(逐文件 sha256 + 解压流)判完整性:压缩流里落在 deflate 填充位 /
	// tar 头 NUL 填充区的字节翻转,解压后内容不变,校验器(正确地)无从发现——单一「翻中点
	// 字节」的假设依赖归档布局(内容一变即翻车)。改为在 32 个均布位置逐一探测:任一位置
	// 检出损坏即满足断言;全部通过才算真回归(概率上不可能,见上)。
	raw, _ := os.ReadFile(archive)
	broken := archive + ".broken"
	detected := false
	for i := 0; i < 32 && !detected; i++ {
		pos := len(raw) * (2*i + 1) / 64 // 覆盖 1/64、3/64、…、63/64,避开彼此
		corrupted := append([]byte(nil), raw...)
		corrupted[pos] ^= 0xFF
		if err := os.WriteFile(broken, corrupted, 0o600); err != nil {
			t.Fatal(err)
		}
		_, verr := ValidateArchive(broken)
		detected = verr != nil
	}
	_ = os.Remove(broken)
	if !detected {
		t.Fatal("corrupted archive passed validation at every probe position")
	}

	// 恢复到「另一台机器」:新数据目录 + 从备份拷来的库文件名一致。
	// 预放一个「现存旧库」,验证安全备份(无旧库 = 全新安装,安全备份为空亦是合法)。
	restoreDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(restoreDir, "pipewright.db"), []byte("old db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(archive, filepath.Join(restoreDir, filepath.Base(archive)), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := ApplyRestore(filepath.Join(restoreDir, filepath.Base(archive)), RestoreOptions{
		Driver:              "sqlite",
		DataDir:             restoreDir,
		DBPath:              filepath.Join(restoreDir, "pipewright.db"),
		AdminPasswordPolicy: AdminPasswordRestore,
	})
	if err != nil {
		t.Fatalf("apply restore: %v", err)
	}
	if !rep.AppliedDB {
		t.Fatalf("db not applied: %+v", rep)
	}
	// 安全备份应记录原库路径。
	if _, err := os.Stat(rep.DBSafetyPath); err != nil {
		t.Fatalf("safety backup missing: %v", err)
	}

	// 打开恢复后的库验证数据。
	st2, err := store.Open(filepath.Join(restoreDir, "pipewright.db"))
	if err != nil {
		t.Fatalf("open restored store: %v", err)
	}
	defer func() { _ = st2.Close() }()
	var note string
	if err := st2.DB.QueryRow(`SELECT note FROM marker WHERE id = 1`).Scan(&note); err != nil {
		t.Fatalf("restored data missing: %v", err)
	}
	if note != "hello-backup" {
		t.Fatalf("restored data mismatch: %q", note)
	}
	// 迁移表随快照带走(不再重复应用)。
	var n int
	if err := st2.DB.QueryRow(`SELECT COUNT(1) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatalf("schema_migrations missing in restored db: %v", err)
	}
}

func TestBackupRetentionAndDelete(t *testing.T) {
	st, dir := newTestStore(t)
	svc := newTestService(t, dir, st)

	if err := svc.SetConfig(context.Background(), Config{RetentionCount: 2}); err != nil {
		t.Fatalf("set config: %v", err)
	}
	// 文件名秒级同拍会重名,串行等待 + 手动重命名规避:这里直接造三条记录验证裁剪 SQL。
	ids := []string{}
	for i := 0; i < 3; i++ {
		rec, err := svc.CreateBackup(context.Background(), CreateInput{Kind: "manual"})
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		waitForBackup(t, svc, rec.ID)
		ids = append(ids, rec.ID)
		if i < 2 { // 最后一轮留给裁剪验证前的存在性断言
			time.Sleep(1100 * time.Millisecond)
		}
	}
	list, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("retention should keep 2, got %d", len(list))
	}
	if list[0].ID == ids[0] {
		t.Fatal("oldest backup should have been pruned")
	}
	// 删除:记录 + 磁盘文件都消失。
	if err := svc.Delete(context.Background(), list[0].ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(svc.BackupsDir(), list[0].FileName)); !os.IsNotExist(err) {
		t.Fatal("archive file should be removed on delete")
	}
}

func TestMasterKeyPassphraseSeal(t *testing.T) {
	fake := make([]byte, 32)
	if _, err := rand.Read(fake); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PIPEWRIGHT_MASTER_KEY", base64.StdEncoding.EncodeToString(fake))

	sealed, err := sealMasterKeyWithPassphrase("correct horse")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if strings.Contains(string(sealed[:3]), "pw1") == false {
		t.Fatal("sealed blob should carry pw1 prefix")
	}
	got, err := openMasterKeyWithPassphrase(sealed, "correct horse")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if string(got) != string(fake) {
		t.Fatal("master key roundtrip mismatch")
	}
	if _, err := openMasterKeyWithPassphrase(sealed, "wrong"); err == nil {
		t.Fatal("wrong passphrase should fail")
	}
}

func TestPendingRestoreMarker(t *testing.T) {
	dir := t.TempDir()
	p, err := ReadPendingRestore(dir)
	if err != nil || p != nil {
		t.Fatalf("no marker expected: %v %v", p, err)
	}
	if err := WritePendingRestore(dir, "restore-staging/x.pwb", "", AdminPasswordKeep); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	p, err = ReadPendingRestore(dir)
	if err != nil || p == nil || p.Archive != "restore-staging/x.pwb" {
		t.Fatalf("marker readback failed: %v %v", p, err)
	}
	if p.AdminPasswordPolicy != string(AdminPasswordKeep) {
		t.Fatalf("admin policy not persisted: %q", p.AdminPasswordPolicy)
	}
	if pass, err := p.ResolvePassphrase(); err != nil || pass != "" {
		t.Fatalf("empty passphrase should resolve empty: %q %v", pass, err)
	}
	if err := ClearPendingRestore(dir); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if p, _ := ReadPendingRestore(dir); p != nil {
		t.Fatal("marker should be gone")
	}

	// 没有策略就不允许写标记(恢复接口没有默认项)。
	if err := WritePendingRestore(dir, "restore-staging/y.pwb", "", ""); err == nil {
		t.Fatal("empty admin policy should be rejected")
	}
	// 旧版本标记缺字段:ApplyPendingRestore 必须拒绝并清理,不能替用户默认。
	oldMarker := `{"archive":"restore-staging/x.pwb","createdAt":"2026-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, pendingMarkerName), []byte(oldMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPendingRestore(RestoreOptions{DataDir: dir, Driver: "sqlite"}); err == nil {
		t.Fatal("pending marker without admin policy should be rejected")
	}
	if p, _ := ReadPendingRestore(dir); p != nil {
		t.Fatal("invalid marker should be cleared after rejection")
	}
}

// TestRestoreAdminPasswordPolicy 验证两种策略:keep 保留当前管理员行,
// restore 采用归档中的管理员行。
func TestRestoreAdminPasswordPolicy(t *testing.T) {
	srcDir := t.TempDir()
	srcSt, err := store.Open(filepath.Join(srcDir, "pipewright.db"))
	if err != nil {
		t.Fatalf("open source store: %v", err)
	}
	defer func() { _ = srcSt.Close() }()
	setAdminRow(t, srcSt, "archived-admin", "hash-archived")
	setAdminTOTP(t, srcSt, "enc-archived")
	setAdminMFAAux(t, srcSt)

	svc := newTestService(t, srcDir, srcSt)
	rec0, err := svc.CreateBackup(context.Background(), CreateInput{Kind: "manual"})
	if err != nil {
		t.Fatalf("create backup: %v", err)
	}
	rec := waitForBackup(t, svc, rec0.ID)
	archive := svc.ArchivePath(&rec)

	t.Run("keep preserves current admin", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "pipewright.db"))
		if err != nil {
			t.Fatalf("open target store: %v", err)
		}
		setAdminRow(t, st, "current-admin", "hash-current")
		setAdminTOTP(t, st, "enc-current")
		_ = st.Close() // ApplyRestore 要替换库文件,连接必须关闭

		rep, err := ApplyRestore(archive, RestoreOptions{
			Driver: "sqlite", DataDir: dir, DBPath: filepath.Join(dir, "pipewright.db"),
			AdminPasswordPolicy: AdminPasswordKeep,
		})
		if err != nil {
			t.Fatalf("apply restore: %v", err)
		}
		if rep.AdminPasswordAction != "kept" {
			t.Fatalf("admin action = %q, want kept", rep.AdminPasswordAction)
		}
		got := readAdminRow(t, dir)
		if got.Username != "current-admin" || got.PasswordHash != "hash-current" {
			t.Fatalf("current admin not preserved: %+v", got)
		}
		// 旧备份/当前库的管理员 MFA 都不能留下,否则会与新口令组合锁死登录。
		if counts := adminMFAOwnerCounts(t, dir); counts["totp_credentials"] != 0 ||
			counts["totp_backup_codes"] != 0 || counts["webauthn_credentials"] != 0 {
			t.Fatalf("admin MFA rows should all be cleared on keep, got %v", counts)
		}
	})

	t.Run("restore adopts archived admin", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "pipewright.db"))
		if err != nil {
			t.Fatalf("open target store: %v", err)
		}
		setAdminRow(t, st, "current-admin", "hash-current")
		_ = st.Close()

		rep, err := ApplyRestore(archive, RestoreOptions{
			Driver: "sqlite", DataDir: dir, DBPath: filepath.Join(dir, "pipewright.db"),
			AdminPasswordPolicy: AdminPasswordRestore,
		})
		if err != nil {
			t.Fatalf("apply restore: %v", err)
		}
		if rep.AdminPasswordAction != "restored" {
			t.Fatalf("admin action = %q, want restored", rep.AdminPasswordAction)
		}
		got := readAdminRow(t, dir)
		if got.Username != "archived-admin" || got.PasswordHash != "hash-archived" {
			t.Fatalf("archived admin not restored: %+v", got)
		}
	})

	t.Run("keep with no current admin clears archived admin", func(t *testing.T) {
		dir := t.TempDir()
		rep, err := ApplyRestore(archive, RestoreOptions{
			Driver: "sqlite", DataDir: dir, DBPath: filepath.Join(dir, "pipewright.db"),
			AdminPasswordPolicy: AdminPasswordKeep,
		})
		if err != nil {
			t.Fatalf("apply restore: %v", err)
		}
		if rep.AdminPasswordAction != "recreated" {
			t.Fatalf("admin action = %q, want recreated", rep.AdminPasswordAction)
		}
		var n int
		st, err := store.Open(filepath.Join(dir, "pipewright.db"))
		if err != nil {
			t.Fatalf("open restored store: %v", err)
		}
		defer func() { _ = st.Close() }()
		if err := st.DB.QueryRow(`SELECT COUNT(1) FROM admin_user`).Scan(&n); err != nil {
			t.Fatalf("count admin: %v", err)
		}
		if n != 0 {
			t.Fatalf("archived admin should be cleared, got %d rows", n)
		}
	})
}

// TestApplyRestoreRequiresAdminPasswordPolicy 确认恢复核心没有默认策略。
func TestApplyRestoreRequiresAdminPasswordPolicy(t *testing.T) {
	_, err := ApplyRestore(filepath.Join(t.TempDir(), "missing.pwb"), RestoreOptions{Driver: "sqlite"})
	if err == nil || !strings.Contains(err.Error(), "管理员密码处理方式") {
		t.Fatalf("missing policy should be rejected, got %v", err)
	}
	if _, err := ApplyRestore(filepath.Join(t.TempDir(), "missing.pwb"), RestoreOptions{
		Driver: "sqlite", AdminPasswordPolicy: "whatever",
	}); err == nil {
		t.Fatal("invalid policy should be rejected")
	}
}

func setAdminRow(t *testing.T, st *store.Store, username, hash string) {
	t.Helper()
	if _, err := st.DB.Exec(`DELETE FROM admin_user`); err != nil {
		t.Fatalf("clear admin: %v", err)
	}
	if _, err := st.DB.Exec(
		`INSERT INTO admin_user (id, username, password_hash, created_at, updated_at)
		 VALUES (1, ?, ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		username, hash,
	); err != nil {
		t.Fatalf("insert admin: %v", err)
	}
}

func setAdminTOTP(t *testing.T, st *store.Store, secretEnc string) {
	t.Helper()
	if _, err := st.DB.Exec(
		`INSERT INTO totp_credentials (owner_key, secret_enc, enabled, created_at, updated_at)
		 VALUES ('admin', ?, 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		secretEnc,
	); err != nil {
		t.Fatalf("insert admin totp: %v", err)
	}
}

// setAdminMFAAux 给管理员补上备用码与 Passkey 行,验证 keep 会把三张 MFA 表一起清空。
func setAdminMFAAux(t *testing.T, st *store.Store) {
	t.Helper()
	if _, err := st.DB.Exec(
		`INSERT INTO totp_backup_codes (owner_key, code_hash, created_at)
		 VALUES ('admin', 'code-hash-x', '2026-01-01T00:00:00Z')`,
	); err != nil {
		t.Fatalf("insert admin backup code: %v", err)
	}
	if _, err := st.DB.Exec(
		`INSERT INTO webauthn_credentials (credential_id, owner_key, public_key, created_at)
		 VALUES ('cred-x', 'admin', 'pubkey-x', '2026-01-01T00:00:00Z')`,
	); err != nil {
		t.Fatalf("insert admin passkey: %v", err)
	}
}

// adminMFAOwnerCounts 统计恢复库三张 MFA 表中属于管理员的行数(表名固定,非用户输入)。
func adminMFAOwnerCounts(t *testing.T, dir string) map[string]int {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "pipewright.db"))
	if err != nil {
		t.Fatalf("open restored store: %v", err)
	}
	defer func() { _ = st.Close() }()
	counts := make(map[string]int, 3)
	for _, table := range []string{"totp_credentials", "totp_backup_codes", "webauthn_credentials"} {
		var n int
		if err := st.DB.QueryRow(
			`SELECT COUNT(1) FROM ` + table + ` WHERE owner_key = 'admin'`,
		).Scan(&n); err != nil {
			t.Fatalf("count admin rows in %s: %v", table, err)
		}
		counts[table] = n
	}
	return counts
}

func readAdminRow(t *testing.T, dir string) adminCredential {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "pipewright.db"))
	if err != nil {
		t.Fatalf("open restored store: %v", err)
	}
	defer func() { _ = st.Close() }()
	got, err := queryAdmin(st.DB)
	if err != nil {
		t.Fatalf("query admin: %v", err)
	}
	if got == nil {
		t.Fatal("admin row missing")
	}
	return *got
}

func TestFormatMySQLValue(t *testing.T) {
	cases := []struct {
		in   any
		bin  bool
		want string
	}{
		{nil, false, "NULL"},
		{int64(42), false, "42"},
		{true, false, "1"},
		{"a'b\\c\nd", false, `'a\'b\\c\nd'`},
		{[]byte{0x00, 0xff}, true, "X'00ff'"},
		{[]byte("plain"), false, `'plain'`},
	}
	for _, c := range cases {
		if got := formatMySQLValue(c.in, c.bin); got != c.want {
			t.Errorf("formatMySQLValue(%#v,%v) = %s, want %s", c.in, c.bin, got, c.want)
		}
	}
}

func TestQuoteMySQLIdent(t *testing.T) {
	if got := quoteMySQLIdent("a`b"); got != "`a``b`" {
		t.Fatalf("got %s", got)
	}
}

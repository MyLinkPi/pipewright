// admin_credentials.go:恢复时「保留当前实例管理员账号/口令」的实现。
//
// 数据库快照会整体替换 admin_user 表,因此 keep 策略必须在替换前读出当前管理员行,
// 替换/回放完成后再写回归档库。SQLite 走文件替换,MySQL 走 dump 回放;两边共用
// 同一行视图,保证恢复出来的登录凭据一致。
package backup

import (
	"database/sql"
	"errors"
	"fmt"
	"os"

	_ "modernc.org/sqlite" // 与 store 相同的纯 Go SQLite 驱动(进程内只注册一次)
)

// adminCredential 是 admin_user(id=1)的可迁移字段。
type adminCredential struct {
	Username     string
	PasswordHash string
	CreatedAt    string
	UpdatedAt    string
}

// adminActionFor 把 keep 策略的执行结果映射为报告动作。
func adminActionFor(snap *adminCredential) string {
	if snap == nil {
		return "recreated"
	}
	return "kept"
}

// appendAdminKeepWarning 记录 keep 策略必然伴随的两点后果:
// 没有当前管理员时由 Bootstrap 重建;管理员 MFA/Passkey 不沿用备份。
func appendAdminKeepWarning(rep *RestoreReport, snap *adminCredential) {
	if snap == nil {
		rep.Warnings = append(rep.Warnings,
			"当前实例没有管理员账号:已清除归档中的管理员,下次启动将重新生成初始管理员口令;恢复库中的管理员两步验证/Passkey 已清除,登录后请重新配置")
		return
	}
	rep.Warnings = append(rep.Warnings,
		"已保留当前管理员口令;恢复库中的管理员两步验证/Passkey 已清除,请登录后重新配置")
}

// readAdminSQLite 从当前 SQLite 库读取管理员行;库文件不存在或表不存在 → (nil, nil)。
// 必须在库文件被移走之前调用(连接会在此函数返回前关闭,避免 Windows 文件占用)。
func readAdminSQLite(dbPath string) (*adminCredential, error) {
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil // 全新安装:没有可保留的当前管理员
		}
		return nil, fmt.Errorf("backup: 检查当前 SQLite 库失败: %w", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("backup: 打开当前 SQLite 库失败: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	exists, err := sqliteTableExists(db, "admin_user")
	if err != nil {
		return nil, fmt.Errorf("backup: 检查当前库管理员表失败: %w", err)
	}
	if !exists {
		return nil, nil
	}
	return queryAdmin(db)
}

// applyAdminSQLite 把管理员行写回恢复后的 SQLite 库。
// snap == nil 表示当前实例没有管理员:删除归档里的管理员行,交给启动期 Bootstrap 重建。
func applyAdminSQLite(dbPath string, snap *adminCredential) error {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return fmt.Errorf("backup: 打开恢复后的 SQLite 库失败: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("backup: 写回管理员(开启事务)失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := sqliteTableExists(tx, "admin_user")
	if err != nil {
		return fmt.Errorf("backup: 检查恢复库管理员表失败: %w", err)
	}
	if !exists {
		if snap != nil {
			return errors.New("backup: 归档数据库缺少 admin_user 表,无法保留当前管理员口令;请选择恢复备份中的管理员")
		}
		// 无当前管理员、归档也没有该表:仍要清掉可能残留的管理员 MFA。
		if err := clearAdminMFA(tx, func(name string) (bool, error) {
			return sqliteTableExists(tx, name)
		}); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("backup: 清除管理员两步验证数据(提交)失败: %w", err)
		}
		return nil
	}
	if _, err := tx.Exec(`DELETE FROM admin_user WHERE id = 1`); err != nil {
		return fmt.Errorf("backup: 清除归档管理员行失败: %w", err)
	}
	if snap != nil {
		if _, err := tx.Exec(
			`INSERT INTO admin_user (id, username, password_hash, created_at, updated_at)
			 VALUES (1, ?, ?, ?, ?)`,
			snap.Username, snap.PasswordHash, snap.CreatedAt, snap.UpdatedAt,
		); err != nil {
			return fmt.Errorf("backup: 写回当前管理员失败: %w", err)
		}
	}
	// 旧库里的管理员两步验证/Passkey 可能绑定的是备份时点的密钥或设备,与保留的
	// 当前口令组合会直接锁死登录;keep 语义下统一清空,由管理员登录后重新配置。
	if err := clearAdminMFA(tx, func(name string) (bool, error) {
		return sqliteTableExists(tx, name)
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("backup: 写回管理员(提交)失败: %w", err)
	}
	return nil
}

// readAdminMySQL 从当前 MySQL 库读取管理员行;表不存在 → (nil, nil)。
func readAdminMySQL(dsn string) (*adminCredential, error) {
	db, err := openRestoreMySQL(dsn)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	exists, err := mysqlTableExists(db, "admin_user")
	if err != nil {
		return nil, fmt.Errorf("backup: 检查当前库管理员表失败: %w", err)
	}
	if !exists {
		return nil, nil
	}
	return queryAdmin(db)
}

// applyAdminMySQL 把管理员行写回回放后的 MySQL 库。snap == nil 的语义同 SQLite。
func applyAdminMySQL(dsn string, snap *adminCredential) error {
	db, err := openRestoreMySQL(dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("backup: 写回管理员(开启事务)失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := mysqlTableExists(tx, "admin_user")
	if err != nil {
		return fmt.Errorf("backup: 检查恢复库管理员表失败: %w", err)
	}
	if !exists {
		if snap != nil {
			return errors.New("backup: 归档数据库缺少 admin_user 表,无法保留当前管理员口令;请选择恢复备份中的管理员")
		}
		if err := clearAdminMFA(tx, func(name string) (bool, error) {
			return mysqlTableExists(tx, name)
		}); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("backup: 清除管理员两步验证数据(提交)失败: %w", err)
		}
		return nil
	}
	if _, err := tx.Exec(`DELETE FROM admin_user WHERE id = 1`); err != nil {
		return fmt.Errorf("backup: 清除归档管理员行失败: %w", err)
	}
	if snap != nil {
		if _, err := tx.Exec(
			`INSERT INTO admin_user (id, username, password_hash, created_at, updated_at)
			 VALUES (1, ?, ?, ?, ?)`,
			snap.Username, snap.PasswordHash, snap.CreatedAt, snap.UpdatedAt,
		); err != nil {
			return fmt.Errorf("backup: 写回当前管理员失败: %w", err)
		}
	}
	// 同 SQLite:keep 不沿用备份中的管理员两步验证/Passkey,避免与当前口令组合锁死。
	if err := clearAdminMFA(tx, func(name string) (bool, error) {
		return mysqlTableExists(tx, name)
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("backup: 写回管理员(提交)失败: %w", err)
	}
	return nil
}

// clearAdminMFA 删除恢复库中 owner_key='admin' 的两步验证/Passkey 数据。
// 表可能来自尚未应用 MFA 迁移的旧备份,不存在则跳过。
func clearAdminMFA(exec interface {
	Exec(query string, args ...any) (sql.Result, error)
}, tableExists func(string) (bool, error)) error {
	for _, table := range []string{"totp_credentials", "totp_backup_codes", "webauthn_credentials"} {
		ok, err := tableExists(table)
		if err != nil {
			return fmt.Errorf("backup: 检查管理员两步验证表 %s 失败: %w", table, err)
		}
		if !ok {
			continue
		}
		if _, err := exec.Exec(`DELETE FROM ` + table + ` WHERE owner_key = 'admin'`); err != nil {
			return fmt.Errorf("backup: 清除管理员两步验证数据(%s)失败: %w", table, err)
		}
	}
	return nil
}

// queryAdmin 读取 id=1 的管理员行;无行 → (nil, nil)。
func queryAdmin(q interface {
	QueryRow(query string, args ...any) *sql.Row
}) (*adminCredential, error) {
	var c adminCredential
	err := q.QueryRow(
		`SELECT username, password_hash, created_at, updated_at FROM admin_user WHERE id = 1`,
	).Scan(&c.Username, &c.PasswordHash, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("backup: 读取当前管理员失败: %w", err)
	}
	return &c, nil
}

// sqliteTableExists 检查 SQLite 表是否存在(接受 *sql.DB / *sql.Tx)。
func sqliteTableExists(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, name string) (bool, error) {
	var n int
	if err := q.QueryRow(
		`SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = ?`, name,
	).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// mysqlTableExists 检查当前库的表是否存在(接受 *sql.DB / *sql.Tx)。
func mysqlTableExists(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, name string) (bool, error) {
	var n int
	if err := q.QueryRow(
		`SELECT COUNT(1) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, name,
	).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// openRestoreMySQL 按恢复 DSN 打开短连接并探活。
func openRestoreMySQL(dsn string) (*sql.DB, error) {
	if dsn == "" {
		return nil, errors.New("backup: mysql 模式恢复需要 MySQLDSN")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("backup: 打开当前 MySQL 库失败: %w", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("backup: 连接当前 MySQL 库失败: %w", err)
	}
	return db, nil
}

// restore_cli.go:CLI 离线恢复子命令(pipewright restore <archive.pwb>)。
// 在 main 打开存储之前分派(与 tunnel-helper 同一先例):进程此时不持有数据库
// 句柄,可安全替换 SQLite 文件 / 回放 MySQL dump。
//
// 用法:
//
//	pipewright restore <archive.pwb> --admin-password-policy restore|keep \
//	    [--passphrase-file <file>] [--yes]
//
// 管理员密码处理方式必填且无默认值:restore=采用归档中的管理员账号/口令,
// keep=保留当前实例的。交互式终端会要求输入 yes 二次确认;自动化场景显式加 --yes。
// 口令亦可经环境变量 PIPEWRIGHT_RESTORE_PASSPHRASE 提供(命令行参数会进 ps,
// 不提供 --passphrase 直传)。恢复前自动把现库转存 restore-safety/。
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/huangchengsir/pipewright/internal/backup"
	"github.com/huangchengsir/pipewright/internal/config"
)

// runRestoreCLI 执行离线恢复,返回进程退出码。
func runRestoreCLI(cfg config.Config, args []string) int {
	const usage = "用法: pipewright restore <archive.pwb> --admin-password-policy restore|keep [--passphrase-file <file>] [--yes]"
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	passFile := fs.String("passphrase-file", "", "包含恢复口令的文件(归档带 master key 时需要)")
	adminPolicyFlag := fs.String("admin-password-policy", "", "管理员密码处理方式(必填):restore=恢复备份中的,keep=保留当前实例的")
	yes := fs.Bool("yes", false, "跳过交互式二次确认(仅供自动化场景显式使用)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	adminPolicy := backup.AdminPasswordPolicy(strings.TrimSpace(*adminPolicyFlag))
	if !adminPolicy.Valid() {
		fmt.Fprintln(os.Stderr, "--admin-password-policy 必填且只能是 restore 或 keep(无默认值)")
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	archive, err := filepath.Abs(rest[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "定位归档失败: %v\n", err)
		return 1
	}

	passphrase := strings.TrimSpace(os.Getenv("PIPEWRIGHT_RESTORE_PASSPHRASE"))
	if passphrase == "" && *passFile != "" {
		raw, err := os.ReadFile(*passFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取口令文件失败: %v\n", err)
			return 1
		}
		passphrase = strings.TrimSpace(string(raw))
	}

	driver, dsn, err := cfg.StoreConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置无效: %v\n", err)
		return 1
	}
	opt := backup.RestoreOptions{Driver: driver, Passphrase: passphrase, AdminPasswordPolicy: adminPolicy}
	if driver == "mysql" {
		opt.MySQLDSN = dsn
		if wd, werr := os.Getwd(); werr == nil {
			opt.DataDir = wd
		} else {
			opt.DataDir = "."
		}
	} else {
		if abs, aerr := filepath.Abs(dsn); aerr == nil {
			opt.DBPath, opt.DataDir = abs, filepath.Dir(abs)
		} else {
			opt.DBPath, opt.DataDir = dsn, filepath.Dir(dsn)
		}
	}

	fmt.Printf("校验归档: %s\n", archive)
	if _, err := backup.ValidateArchive(archive); err != nil {
		fmt.Fprintf(os.Stderr, "归档校验失败: %v\n", err)
		return 1
	}
	policyLabel := "恢复备份中的管理员账号与口令"
	if adminPolicy == backup.AdminPasswordKeep {
		policyLabel = "保留当前实例的管理员账号与口令"
	}
	fmt.Printf("管理员密码处理: %s\n", policyLabel)
	if !*yes {
		fmt.Print("此操作会替换当前数据库。确认请再次输入 yes(其他任意输入取消): ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(strings.ToLower(line)) != "yes" {
			fmt.Println("已取消,未做任何修改。")
			return 1
		}
	}
	fmt.Println("应用恢复(恢复前会把现数据转存到 restore-safety/)…")
	rep, err := backup.ApplyRestore(archive, opt)
	if err != nil {
		fmt.Fprintf(os.Stderr, "恢复失败: %v\n(现库已转存 restore-safety/,如需回退把它复制回原位即可)\n", err)
		return 1
	}

	fmt.Println("恢复完成:")
	if rep.AppliedDB {
		fmt.Printf("  - 数据库已恢复(此前数据备份在 %s)\n", rep.DBSafetyPath)
	}
	if rep.AppliedAcme {
		fmt.Println("  - acme/ 证书账号目录已恢复")
	}
	if rep.AppliedArtifacts {
		fmt.Println("  - artifacts/ 制品库已恢复")
	}
	switch rep.AdminPasswordAction {
	case "restored":
		fmt.Println("  - 管理员账号与口令:已采用备份中的")
	case "kept":
		fmt.Println("  - 管理员账号与口令:已保留当前实例的")
	case "recreated":
		fmt.Println("  - 管理员账号与口令:当前实例没有管理员,已清除备份中的管理员;首次启动将重新生成")
	}
	switch rep.MasterKeyAction {
	case "written":
		fmt.Printf("  - master key 已写入 %s\n", rep.MasterKeyFilePath)
		fmt.Println("    请将其配置为 PIPEWRIGHT_MASTER_KEY(或 PIPEWRIGHT_MASTER_KEY_FILE 指向该文件)后再启动,并妥善保管/删除该文件")
	case "present":
		fmt.Println("  - 警告:归档携带 master key 但未提供口令,未恢复;请配置原 PIPEWRIGHT_MASTER_KEY 或带口令重试")
	}
	for _, w := range rep.Warnings {
		fmt.Printf("  - 注意: %s\n", w)
	}
	fmt.Println("现在可以启动 pipewright 服务了。")
	return 0
}

// backupRestoreOptions 由 driver+dsn 推导恢复/备份的数据落点(mysql 模式数据目录
// = 工作目录,与 admin_password.txt 的落盘惯例一致)。
func backupRestoreOptions(driver, dsn string) backup.RestoreOptions {
	opt := backup.RestoreOptions{Driver: driver}
	if driver == "mysql" {
		opt.MySQLDSN = dsn
		if wd, werr := os.Getwd(); werr == nil {
			opt.DataDir = wd
		} else {
			opt.DataDir = "."
		}
		return opt
	}
	if abs, aerr := filepath.Abs(dsn); aerr == nil {
		opt.DBPath, opt.DataDir = abs, filepath.Dir(abs)
	} else {
		opt.DBPath, opt.DataDir = dsn, filepath.Dir(dsn)
	}
	return opt
}

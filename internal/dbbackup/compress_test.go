package dbbackup

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDumpExt(t *testing.T) {
	cases := []struct {
		kind, compression, want string
	}{
		{KindMySQL, "none", "sql"},
		{KindMySQL, "gzip", "sql.gz"},
		{KindMySQL, "zstd", "sql.zst"},
		{KindPostgres, "gzip", "sql.gz"},
		{KindRedis, "none", "rdb"},
		{KindRedis, "gzip", "rdb.gz"},
		{KindRedis, "zstd", "rdb.zst"},
		{KindMySQL, "", "sql"},
		{KindMySQL, "brotli", "sql"}, // 未知值防御性按不压缩
	}
	for _, c := range cases {
		if got := dumpExt(c.kind, c.compression); got != c.want {
			t.Fatalf("dumpExt(%s,%s) = %s, want %s", c.kind, c.compression, got, c.want)
		}
	}
}

// TestDumpToFileRoundTrip 三种压缩方式写读闭环:注入假 dump 写已知内容,
// openDumpReader 读回相等;raw 返回压缩前字节数。
func TestDumpToFileRoundTrip(t *testing.T) {
	content := strings.Repeat("INSERT INTO t VALUES (1);\n", 500)
	for _, compression := range []string{"none", "gzip", "zstd"} {
		t.Run(compression, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "dump."+dumpExt(KindMySQL, compression))
			raw, err := dumpToFile(p, compression, func(w io.Writer) error {
				_, err := io.WriteString(w, content)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if raw != int64(len(content)) {
				t.Fatalf("raw = %d, want %d", raw, len(content))
			}
			rc, err := openDumpReader(p)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Fatal("roundtrip content mismatch")
			}
			if compression != "none" {
				fi, err := os.Stat(p)
				if err != nil {
					t.Fatal(err)
				}
				if fi.Size() >= int64(len(content)) {
					t.Fatalf("compressed file should be smaller: %d >= %d", fi.Size(), len(content))
				}
			}
		})
	}
}

// TestOpenDumpReaderMagicIndependent 嗅探只看内容不看扩展名:
// gzip 内容命名 .sql 仍解压;明文命名 .sql.gz 仍直通。
func TestOpenDumpReaderMagicIndependent(t *testing.T) {
	dir := t.TempDir()
	content := "CREATE TABLE t (id int);\n"

	gzPath := filepath.Join(dir, "misnamed.sql")
	if _, err := dumpToFile(gzPath, "gzip", func(w io.Writer) error {
		_, err := io.WriteString(w, content)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rc, err := openDumpReader(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != content {
		t.Fatalf("gzip content named .sql should decompress, got %q", got)
	}

	plainPath := filepath.Join(dir, "misnamed.sql.gz")
	if err := writeFile(plainPath, content); err != nil {
		t.Fatal(err)
	}
	rc, err = openDumpReader(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != content {
		t.Fatalf("plain content named .gz should pass through, got %q", got)
	}
}

// TestDumpToFileEmpty 空 dump:raw=0;压缩产物磁盘非 0 字节(空判据必须用 raw)。
func TestDumpToFileEmpty(t *testing.T) {
	for _, compression := range []string{"none", "gzip", "zstd"} {
		p := filepath.Join(t.TempDir(), "empty."+dumpExt(KindMySQL, compression))
		raw, err := dumpToFile(p, compression, func(io.Writer) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if raw != 0 {
			t.Fatalf("%s: raw = %d, want 0", compression, raw)
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if compression != "none" && fi.Size() == 0 {
			t.Fatalf("%s: compressed empty dump should still have header bytes on disk", compression)
		}
	}
}

// TestDumpToFileFailureRemoves dump 失败即删文件,不留半截产物。
func TestDumpToFileFailureRemoves(t *testing.T) {
	for _, compression := range []string{"none", "gzip", "zstd"} {
		p := filepath.Join(t.TempDir(), "bad."+dumpExt(KindMySQL, compression))
		_, err := dumpToFile(p, compression, func(w io.Writer) error {
			_, _ = io.WriteString(w, "partial")
			return errors.New("boom")
		})
		if err == nil {
			t.Fatal("dump error should propagate")
		}
		if _, serr := os.Stat(p); !os.IsNotExist(serr) {
			t.Fatalf("%s: failed dump file should be removed", compression)
		}
	}
}

// TestOpenDumpReaderShortFile 1-3 字节短文件嗅探不 panic,内容直通。
func TestOpenDumpReaderShortFile(t *testing.T) {
	for _, content := range []string{"", "x", "\x1f", "\x28\xb5"} {
		p := filepath.Join(t.TempDir(), "short.sql")
		if err := writeFile(p, content); err != nil {
			t.Fatal(err)
		}
		rc, err := openDumpReader(p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != content {
			t.Fatalf("short file %q: got %q", content, got)
		}
	}
}

// TestPgNeedsPsqlCompressed 压缩的 pg_dumpall 产物仍能被 \connect 嗅探命中。
func TestPgNeedsPsqlCompressed(t *testing.T) {
	for _, compression := range []string{"gzip", "zstd"} {
		p := filepath.Join(t.TempDir(), "dumpall."+dumpExt(KindPostgres, compression))
		if _, err := dumpToFile(p, compression, func(w io.Writer) error {
			_, err := io.WriteString(w, "SET x;\n\\connect appdb\n")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !pgNeedsPsql(p) {
			t.Fatalf("%s: compressed pg_dumpall dump should be detected", compression)
		}
	}
}

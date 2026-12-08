// compress.go 收纳实例备份的压缩写读:写侧按配置包 gzip/zstd 流式落盘,
// 读侧按文件魔数嗅探解压(不依赖扩展名——上传/云端文件后缀不可信),旧裸文件透明直通。
package dbbackup

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
)

// dumpExt 返回备份文件扩展名(不含点);未知压缩值按不压缩处理(防御)。
func dumpExt(kind, compression string) string {
	ext := "sql"
	if kind == KindRedis {
		ext = "rdb"
	}
	switch compression {
	case "gzip":
		return ext + ".gz"
	case "zstd":
		return ext + ".zst"
	default:
		return ext
	}
}

// countingWriter 统计写入字节数(压缩前口径,用于空 dump 判据)。
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// dumpToFile 落盘一次 dump(可选压缩),返回压缩前字节数。
// dump/压缩收尾失败即删文件;抽成独立函数便于注入假 dump 做单测(不触网)。
func dumpToFile(path, compression string, dump func(io.Writer) error) (int64, error) {
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	var w io.Writer = f
	var finish func() error // nil = 不压缩
	switch compression {
	case "gzip":
		gw := gzip.NewWriter(f)
		w, finish = gw, gw.Close
	case "zstd":
		zw, zerr := zstd.NewWriter(f)
		if zerr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return 0, zerr
		}
		w, finish = zw, zw.Close
	}
	// 计数在压缩器之上:dump → 计数 → 压缩器 → 文件,统计压缩前口径。
	cnt := &countingWriter{w: w}
	dumpErr := dump(cnt)
	if finish != nil {
		// 压缩器 Close 刷缓冲+写校验和,错误必须计入失败(不能沿用忽略风格)。
		if cerr := finish(); cerr != nil && dumpErr == nil {
			dumpErr = fmt.Errorf("压缩收尾失败: %w", cerr)
		}
	}
	_ = f.Close() // 顺序:压缩器先 Close 再关文件
	if dumpErr != nil {
		_ = os.Remove(path)
		return 0, dumpErr
	}
	return cnt.n, nil
}

// openDumpReader 打开备份文件并按魔数嗅探 gzip(1f8b)/zstd(28B52FFD)透明解压;
// 明文返回 bufio 包装(Peek 已预读字节,不能返回裸文件)。Close 同时释放解压器与文件。
func openDumpReader(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	br := bufio.NewReader(f)
	magic, _ := br.Peek(4) // 短文件返回 io.EOF+部分字节,容忍
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		zr, zerr := gzip.NewReader(br) // 立即校验头,坏文件早失败
		if zerr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("gzip 头无效: %w", zerr)
		}
		return &dumpReadCloser{Reader: zr, closers: []func(){func() { _ = zr.Close() }, func() { _ = f.Close() }}}, nil
	case len(magic) == 4 && magic[0] == 0x28 && magic[1] == 0xB5 && magic[2] == 0x2F && magic[3] == 0xFD:
		zd, zerr := zstd.NewReader(br)
		if zerr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("zstd 头无效: %w", zerr)
		}
		return &dumpReadCloser{Reader: zd, closers: []func(){zd.Close, func() { _ = f.Close() }}}, nil
	default:
		return &dumpReadCloser{Reader: br, closers: []func(){func() { _ = f.Close() }}}, nil
	}
}

// dumpReadCloser 组合解压流与底层文件的关闭(zstd Decoder.Close 无返回值但必须调用以释放 goroutine)。
type dumpReadCloser struct {
	io.Reader
	closers []func()
}

func (d *dumpReadCloser) Close() error {
	for _, fn := range d.closers {
		fn()
	}
	return nil
}

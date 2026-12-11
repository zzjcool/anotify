// Package atomicfile 是节点内唯一的原子写入口：Write 或 Create→Write→Commit（同目录 tmp → fsync → rename；Options.DirSync 加目录 fsync，Options.Chmod 换设权实现，install 的故障注入测试用它；Writer.Close 后仍可 Commit，Abort 幂等删临时文件）。 @count go test ./cmd/anode/internal/atomicfile -count=1
package atomicfile

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

const Prefix = ".atomic-"

var residualPrefixes = []string{
	Prefix,
	".meta-",
	".anode-upgrade-",
	".anode-install-",
	".applied.yaml.tmp-",
	".artifact.yaml.tmp-",
	"index.done.",
}

type Options struct {
	DirSync bool
	Chmod   func(*os.File, os.FileMode) error
}

type Writer struct {
	target   string
	tmpName  string
	f        *os.File
	opts     Options
	finished bool
}

func Write(path string, data []byte, mode os.FileMode, opts Options) error {
	w, err := Create(path, mode, opts)
	if err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		w.Abort()
		return fmt.Errorf("atomicfile: 写入 %s: %w", path, err)
	}
	return w.Commit()
}

func Create(path string, mode os.FileMode, opts Options) (*Writer, error) {
	f, err := os.CreateTemp(filepath.Dir(path), Prefix+"*")
	if err != nil {
		return nil, fmt.Errorf("atomicfile: 创建 %s 的临时文件: %w", path, err)
	}
	w := &Writer{target: path, tmpName: f.Name(), f: f, opts: opts}
	chmod := opts.Chmod
	if chmod == nil {
		chmod = func(f *os.File, mode os.FileMode) error { return f.Chmod(mode) }
	}
	if err := chmod(f, mode); err != nil {
		w.Abort()
		return nil, fmt.Errorf("atomicfile: 设置 %s 的临时文件权限: %w", path, err)
	}
	return w, nil
}

func (w *Writer) File() *os.File { return w.f }

func (w *Writer) Name() string { return w.tmpName }

func (w *Writer) Write(p []byte) (int, error) {
	if w.f == nil {
		return 0, fmt.Errorf("atomicfile: %s 的临时文件已关闭", w.target)
	}
	return w.f.Write(p)
}

func (w *Writer) Sync() error {
	if w.f == nil {
		return fmt.Errorf("atomicfile: %s 的临时文件已关闭", w.target)
	}
	return w.f.Sync()
}

func (w *Writer) Close() error {
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

func (w *Writer) Abort() {
	if w.finished {
		return
	}
	w.finished = true
	if err := w.Close(); err != nil {
		slog.Warn("atomicfile: 关闭临时文件失败", "event", "atomicfile.abort_close_failed", "error", err.Error(), "target", w.target)
	}
	if err := os.Remove(w.tmpName); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("atomicfile: 删除临时文件失败", "event", "atomicfile.abort_remove_failed", "error", err.Error(), "target", w.target)
	}
}

func (w *Writer) Commit() error {
	if w.finished {
		return fmt.Errorf("atomicfile: %s 已经收口", w.target)
	}
	if w.f != nil {
		if err := w.f.Sync(); err != nil {
			w.Abort()
			return fmt.Errorf("atomicfile: fsync %s: %w", w.target, err)
		}
		if err := w.Close(); err != nil {
			w.Abort()
			return fmt.Errorf("atomicfile: 关闭 %s 的临时文件: %w", w.target, err)
		}
	}
	if err := os.Rename(w.tmpName, w.target); err != nil {
		w.Abort()
		return fmt.Errorf("atomicfile: 落盘 %s: %w", w.target, err)
	}
	w.finished = true
	if w.opts.DirSync {
		if d, err := os.Open(filepath.Dir(w.target)); err == nil {
			syncErr := d.Sync()
			_ = d.Close()
			if syncErr != nil {
				return fmt.Errorf("atomicfile: fsync 目录 %s: %w", w.target, syncErr)
			}
		}
	}
	return nil
}

func Sweep(root string) ([]string, error) {
	if strings.TrimSpace(root) == "" {
		return nil, nil
	}
	var removed []string
	var errs []error
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			errs = append(errs, err)
			return nil
		}
		if d.IsDir() || !isResidual(d.Name()) {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("atomicfile: 清理残留 %s: %w", path, rmErr))
			return nil
		}
		removed = append(removed, path)
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, os.ErrNotExist) {
		errs = append(errs, walkErr)
	}
	return removed, errors.Join(errs...)
}

func isResidual(name string) bool {
	for _, prefix := range residualPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

package resultspool

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestListObjectsEnumeratesOnlyValidObjectNames(t *testing.T) {
	s := newSpool(t)
	writeObject(t, s, "obj_alpha01", []byte("aaaa"))
	writeObject(t, s, "obj_beta02", []byte("bb"))

	if err := os.WriteFile(filepath.Join(objectsDir(s), "stray.tmp"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write stray: %v", err)
	}
	if err := os.Mkdir(filepath.Join(objectsDir(s), "somedir"), 0o700); err != nil {
		t.Fatalf("mkdir in objects: %v", err)
	}

	scan, err := ListObjectsAt(s.Root())
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(scan.Objects) != 2 {
		t.Fatalf("只应列出合法对象名，得到 %+v", scan.Objects)
	}
	if scan.Objects[0].ID != "obj_alpha01" || scan.Objects[1].ID != "obj_beta02" {
		t.Fatalf("ListObjects 必须按 id 升序，得到 %+v", scan.Objects)
	}
	if scan.Objects[0].Bytes != 4 || scan.Objects[1].Bytes != 2 {
		t.Fatalf("Bytes 必须是磁盘上的真实字节数，得到 %+v", scan.Objects)
	}
	if scan.Objects[0].ModTime.IsZero() {
		t.Fatalf("ModTime 必须有值：%+v", scan.Objects[0])
	}
	if len(scan.Ignored) != 2 || scan.Ignored[0] != "somedir" || scan.Ignored[1] != "stray.tmp" {
		t.Fatalf("非法名/非普通文件必须进 Ignored（不碰），得到 %+v", scan.Ignored)
	}
}

func TestListObjectsEmptyPool(t *testing.T) {
	s := newSpool(t)
	scan, err := ListObjectsAt(s.Root())
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if scan.Objects == nil || len(scan.Objects) != 0 {
		t.Fatalf("空池必须返回空切片（不是 nil），得到 %+v", scan.Objects)
	}
	if scan.Ignored == nil || len(scan.Ignored) != 0 {
		t.Fatalf("空池的 Ignored 也必须是空切片，得到 %+v", scan.Ignored)
	}
}

func TestListObjectsIgnoresSymlinks(t *testing.T) {
	s := newSpool(t)
	writeObject(t, s, "obj_real01", []byte("aa"))

	target := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(target, []byte("outside"), 0o600); err != nil {
		t.Fatalf("write symlink target: %v", err)
	}
	link := filepath.Join(objectsDir(s), "obj_link01")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	scan, err := ListObjectsAt(s.Root())
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(scan.Objects) != 1 || scan.Objects[0].ID != "obj_real01" {
		t.Fatalf("符号链接不得算作托管对象，得到 %+v", scan.Objects)
	}
	if len(scan.Ignored) != 1 || scan.Ignored[0] != "obj_link01" {
		t.Fatalf("符号链接必须进 Ignored，得到 %+v", scan.Ignored)
	}

	if err := s.Remove("obj_link01"); err != nil {
		t.Fatalf("Remove(符号链接): %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("删链接不得动目标文件：%v", err)
	}
}

func TestListObjectsAtIsReadOnly(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "tmp"), 0o700); err != nil {
		t.Fatalf("mkdir tmp: %v", err)
	}
	draft := filepath.Join(root, "tmp", "draft-0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(draft, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write draft: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(draft, old, old); err != nil {
		t.Fatalf("chtimes draft: %v", err)
	}

	scan, err := ListObjectsAt(root)
	if err != nil {
		t.Fatalf("ListObjectsAt: %v", err)
	}
	if len(scan.Objects) != 0 || len(scan.Ignored) != 0 {
		t.Fatalf("没有 objects/ 时必须是空扫描，得到 %+v", scan)
	}
	if _, err := os.Stat(filepath.Join(root, "objects")); !os.IsNotExist(err) {
		t.Fatalf("只读扫描不得创建 objects/：err=%v", err)
	}
	if _, err := os.Stat(draft); err != nil {
		t.Fatalf("只读扫描不得清理 tmp/ 草稿：%v", err)
	}
}

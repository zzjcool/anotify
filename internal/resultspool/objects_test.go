package resultspool

import (
	"os"
	"path/filepath"
	"testing"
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

	scan, err := s.ListObjects()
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
	scan, err := s.ListObjects()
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

package resultspool

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"time"
)

type ObjectMeta struct {
	ID      string
	Bytes   int64
	ModTime time.Time
}

type ObjectScan struct {
	Objects []ObjectMeta
	Ignored []string
}

func (s *Store) ListObjects() (ObjectScan, error) {
	entries, err := os.ReadDir(s.objects)
	if err != nil {
		return ObjectScan{}, fmt.Errorf("resultspool: 扫描对象目录 %s: %w", s.objects, err)
	}
	out := ObjectScan{Objects: []ObjectMeta{}, Ignored: []string{}}
	for _, e := range entries {
		if err := validateObjectID(e.Name()); err != nil {
			out.Ignored = append(out.Ignored, e.Name())
			continue
		}
		info, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return ObjectScan{}, fmt.Errorf("resultspool: 检查对象 %s: %w", e.Name(), err)
		}
		if !info.Mode().IsRegular() {
			out.Ignored = append(out.Ignored, e.Name())
			continue
		}
		out.Objects = append(out.Objects, ObjectMeta{ID: e.Name(), Bytes: info.Size(), ModTime: info.ModTime()})
	}
	sort.Slice(out.Objects, func(i, j int) bool { return out.Objects[i].ID < out.Objects[j].ID })
	sort.Strings(out.Ignored)
	return out, nil
}

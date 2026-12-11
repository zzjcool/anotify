package store

type Clock interface {
	Now() int64
}

type clockHolder struct{ c Clock }

func (d *DB) SetClock(c Clock) {
	if c == nil {
		d.clock.Store(nil)
		return
	}
	d.clock.Store(&clockHolder{c: c})
}

func (d *DB) Clock() Clock {
	if h := d.clock.Load(); h != nil {
		return h.c
	}
	return realClock{}
}

func (d *DB) now() int64 {
	if h := d.clock.Load(); h != nil {
		return h.c.Now()
	}
	return Now()
}

type realClock struct{}

func (realClock) Now() int64 { return Now() }

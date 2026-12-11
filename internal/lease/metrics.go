package lease

type Counters struct {
	Requeued  int64
	Abandoned int64
}

func (s *Sweeper) Counters() Counters {
	if s == nil {
		return Counters{}
	}
	return Counters{
		Requeued:  s.requeuedTotal.Load(),
		Abandoned: s.abandonedTotal.Load(),
	}
}

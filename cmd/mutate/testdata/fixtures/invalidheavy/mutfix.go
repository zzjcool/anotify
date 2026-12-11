package mutfix

func Split(n int) (int, int) {
	q, r := split(n)
	return q, r
}

func split(n int) (int, int) {
	return n / 2, n % 2
}

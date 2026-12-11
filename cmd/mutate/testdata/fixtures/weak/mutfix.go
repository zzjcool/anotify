package mutfix

var seen int

func bucket(n int) int {
	record(n)
	if n < 5 {
		return 1
	}
	return 2
}

func record(n int) { seen += n }

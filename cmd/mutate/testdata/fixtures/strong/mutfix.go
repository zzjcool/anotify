package mutfix

var seen int

func Bucket(n int) int {
	record(n)
	if n < 5 {
		return 1
	}
	return 2
}

func record(n int) { seen += n }

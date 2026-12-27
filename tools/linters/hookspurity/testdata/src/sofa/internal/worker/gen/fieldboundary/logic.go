package fieldboundary

type policy struct {
	cache map[string]int // want `\[HP005\].*"cache"`
}

func (l *Logic) Decide() {}

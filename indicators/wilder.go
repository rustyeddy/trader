package indicators

// wilder is Wilder's recursive average of a stream of samples: the arithmetic
// mean of the first period samples, then value = ((period-1)*value +
// sample)/period. It is ready once it has seen period samples.
type wilder struct {
	period int
	n      int     // samples seen, up to period
	sum    float64 // of the seed samples
	value  float64
}

func (w *wilder) add(sample float64) {
	if w.n < w.period {
		w.sum += sample
		w.n++
		if w.n == w.period {
			w.value = w.sum / float64(w.period)
		}
		return
	}
	p := float64(w.period)
	w.value = ((p-1)*w.value + sample) / p
}

func (w *wilder) ready() bool {
	return w.n == w.period
}

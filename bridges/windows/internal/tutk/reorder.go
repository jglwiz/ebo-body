package tutk

// ReorderBuffer buffers a small window of out-of-order UDP packets identified
// by 16-bit wrapping sequence numbers and delivers them in ascending order.
type ReorderBuffer[T any] struct {
	init    bool
	nextSeq uint16
	maxBuf  int
	buf     map[uint16]T
	Gaps    int
	Reord   int
	Wraps   int
}

func NewReorderBuffer[T any](maxBuf int) *ReorderBuffer[T] {
	if maxBuf < 2 {
		maxBuf = 2
	}
	return &ReorderBuffer[T]{
		maxBuf: maxBuf,
		buf:    make(map[uint16]T, maxBuf),
	}
}

func (r *ReorderBuffer[T]) Reset() {
	r.init = false
	r.nextSeq = 0
	clear(r.buf)
}

// Push inserts item with 16-bit seq and returns all items ready to emit in order.
func (r *ReorderBuffer[T]) Push(seq uint16, item T) []T {
	if !r.init {
		r.init = true
		r.nextSeq = seq + 1
		return []T{item}
	}

	diff := int16(seq - r.nextSeq)
	if diff < 0 {
		// Duplicate or late packet behind already-emitted sequence
		r.Reord++
		return nil
	}

	if diff == 0 {
		out := []T{item}
		prev := r.nextSeq
		r.nextSeq++
		if r.nextSeq < prev {
			r.Wraps++
		}
		return r.drain(out)
	}

	// Future packet: buffer it until missing sequence arrives or window overflows
	r.Reord++
	r.buf[seq] = item

	var out []T
	for len(r.buf) >= r.maxBuf {
		// Advance past oldest missing sequence so a lost UDP packet never stalls playback
		prev := r.nextSeq
		r.nextSeq++
		if r.nextSeq < prev {
			r.Wraps++
		}
		r.Gaps++
		out = r.drain(out)
	}
	return out
}

func (r *ReorderBuffer[T]) drain(out []T) []T {
	for {
		v, ok := r.buf[r.nextSeq]
		if !ok {
			return out
		}
		delete(r.buf, r.nextSeq)
		out = append(out, v)
		prev := r.nextSeq
		r.nextSeq++
		if r.nextSeq < prev {
			r.Wraps++
		}
	}
}

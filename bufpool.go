package gusset

import (
	"errors"
	"fmt"
	"sync"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

const (
	// maxPooledBufBytes is the largest payload size eligible for per-handle
	// scratch buffer pooling (1 MiB). Larger payloads still work through
	// CallPooled by allocating and freeing a single-use Rust buffer.
	maxPooledBufBytes = 1 << 20

	// defaultMaxPoolBytes caps total idle pooled Rust bytes per handle when
	// WithBufferBudget is not set (16 MiB).
	defaultMaxPoolBytes = 16 << 20
)

type pooledBuf struct {
	id       uint64
	data     []byte
	budgeted int64
}

// bufPool is a bounded per-handle exact-size LRU pool of Rust scratch buffers
// used by Handle.CallPooled. Exact-size pooling matches Rust's fixed-length
// RawBuffer slots without changing the C ABI (gusset_submit takes a buffer_id
// with no sub-slice length override).
//
// Entries are kept in LRU order (index 0 is oldest, len-1 is most recently
// used) in a small contiguous slice so steady-state acquire/release make zero
// Go heap allocations.
type bufPool struct {
	mu        sync.Mutex
	entries   []pooledBuf
	idleBytes int64
	maxPerSz  int
	maxCount  int
	maxBytes  int64
}

func newBufPool(poolSize int, bufBudget int64) bufPool {
	maxCount := poolSize * 4
	if maxCount < 16 {
		maxCount = 16
	}
	maxBytes := int64(defaultMaxPoolBytes)
	if bufBudget > 0 && bufBudget < maxBytes {
		maxBytes = bufBudget
	}
	return bufPool{
		entries:  make([]pooledBuf, 0, maxCount),
		maxPerSz: poolSize,
		maxCount: maxCount,
		maxBytes: maxBytes,
	}
}

func (p *bufPool) acquire(size int) (pooledBuf, bool) {
	p.mu.Lock()
	for i := len(p.entries) - 1; i >= 0; i-- {
		if len(p.entries[i].data) == size {
			e := p.entries[i]
			copy(p.entries[i:], p.entries[i+1:])
			p.entries[len(p.entries)-1] = pooledBuf{}
			p.entries = p.entries[:len(p.entries)-1]
			p.idleBytes -= int64(size)
			p.mu.Unlock()
			return e, true
		}
	}
	p.mu.Unlock()
	return pooledBuf{}, false
}

func (p *bufPool) release(s *handleState, e pooledBuf) {
	size := int64(len(e.data))
	if size <= 0 || size > maxPooledBufBytes || s.closed.Load() || s.poisoned.Load() {
		s.freePooledBuf(e)
		return
	}

	var stackEvicted [4]pooledBuf
	evicted := stackEvicted[:0]

	p.mu.Lock()
	if s.closed.Load() || s.poisoned.Load() || size > p.maxBytes || p.maxPerSz <= 0 {
		p.mu.Unlock()
		s.freePooledBuf(e)
		return
	}
	sameSize := 0
	for i := range p.entries {
		if len(p.entries[i].data) == len(e.data) {
			sameSize++
		}
	}
	if sameSize >= p.maxPerSz {
		p.mu.Unlock()
		s.freePooledBuf(e)
		return
	}
	p.entries = append(p.entries, e)
	p.idleBytes += size
	for len(p.entries) > p.maxCount || p.idleBytes > p.maxBytes {
		victim := p.entries[0]
		copy(p.entries, p.entries[1:])
		p.entries[len(p.entries)-1] = pooledBuf{}
		p.entries = p.entries[:len(p.entries)-1]
		p.idleBytes -= int64(len(victim.data))
		evicted = append(evicted, victim)
	}
	p.mu.Unlock()

	for _, v := range evicted {
		s.freePooledBuf(v)
	}
}

// evictForBudget evicts least-recently-used idle buffers until at least need
// bytes have been freed (or the pool is empty) so NewBuffer or CallPooled can
// reclaim WithBufferBudget headroom.
func (p *bufPool) evictForBudget(s *handleState, need int64) int64 {
	var stackEvicted [8]pooledBuf
	evicted := stackEvicted[:0]
	var freed int64

	p.mu.Lock()
	for len(p.entries) > 0 && freed < need {
		victim := p.entries[0]
		copy(p.entries, p.entries[1:])
		p.entries[len(p.entries)-1] = pooledBuf{}
		p.entries = p.entries[:len(p.entries)-1]
		sz := int64(len(victim.data))
		p.idleBytes -= sz
		freed += victim.budgeted
		evicted = append(evicted, victim)
	}
	p.mu.Unlock()

	for _, v := range evicted {
		s.freePooledBuf(v)
	}
	return freed
}

// drainAll removes and returns every idle pooled buffer. Called during
// handleState.close() under cgoMu.Lock() after s.closed is set.
func (p *bufPool) drainAll() []pooledBuf {
	p.mu.Lock()
	if len(p.entries) == 0 {
		p.mu.Unlock()
		return nil
	}
	out := make([]pooledBuf, len(p.entries))
	copy(out, p.entries)
	clear(p.entries)
	p.entries = p.entries[:0]
	p.idleBytes = 0
	p.mu.Unlock()
	return out
}

func (s *handleState) freePooledBuf(e pooledBuf) {
	if e.id != 0 {
		_ = s.bufFree(e.id)
	}
	s.releaseBudget(e.budgeted)
}

func (s *handleState) reserveBudgetWithEviction(n int64) bool {
	if s.bufBudget <= 0 {
		return true
	}
	if s.reserveBudget(n) {
		return true
	}
	if n > s.bufBudget {
		return false
	}
	for {
		shortfall := s.bufBytes.Load() + n - s.bufBudget
		if shortfall <= 0 {
			if s.reserveBudget(n) {
				return true
			}
			continue
		}
		if s.bufPool.evictForBudget(s, shortfall) == 0 {
			return s.reserveBudget(n)
		}
		if s.reserveBudget(n) {
			return true
		}
	}
}

func (s *handleState) allocPooledBuf(n int) (pooledBuf, error) {
	if n <= 0 {
		return pooledBuf{}, &Error{Code: ErrBadArg.Code, Msg: "buffer size must be greater than zero"}
	}
	if n > MaxBufferBytes {
		return pooledBuf{}, &Error{Code: ErrBadArg.Code, Msg: fmt.Sprintf("buffer size exceeds maximum %d bytes", MaxBufferBytes)}
	}
	if s.closed.Load() {
		return pooledBuf{}, ErrClosed
	}
	if s.poisoned.Load() {
		return pooledBuf{}, errHandlePoisoned
	}

	var charge int64
	if s.bufBudget > 0 {
		if !s.reserveBudgetWithEviction(int64(n)) {
			return pooledBuf{}, ErrBufferBudget
		}
		charge = int64(n)
	}
	if !s.enterCgo() {
		s.releaseBudget(charge)
		return pooledBuf{}, ErrClosed
	}
	if s.poisoned.Load() {
		s.cgoMu.RUnlock()
		s.releaseBudget(charge)
		return pooledBuf{}, errHandlePoisoned
	}
	id, slice, err := ffi.BufAlloc(s.ptr, n)
	s.cgoMu.RUnlock()

	if err != nil {
		s.releaseBudget(charge)
		if errors.Is(err, ErrPoisoned) {
			s.poisoned.Store(true)
		}
		return pooledBuf{}, err
	}
	return pooledBuf{id: id, data: slice, budgeted: charge}, nil
}

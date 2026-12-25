package client

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// ThrottleMaxWaitDuration is the longest single wait of a throttled read, which
// keeps reads in small, regular steps.
const ThrottleMaxWaitDuration = 100 * time.Millisecond

// bandwidthLimiter is a token bucket that any number of transfers can share. It
// holds at most one second worth of bytes.
type bandwidthLimiter struct {
	mu         sync.Mutex
	rate       float64 // bytes per second
	tokens     float64
	lastRefill time.Time
}

func newBandwidthLimiter(bytesPerSec int64) *bandwidthLimiter {
	rate := float64(max(bytesPerSec, 1))
	return &bandwidthLimiter{rate: rate, tokens: rate, lastRefill: time.Now()}
}

// take waits until at least one byte may be transferred and returns how many
// of the wanted bytes are granted.
func (bl *bandwidthLimiter) take(want int) int {
	for {
		bl.mu.Lock()
		now := time.Now()
		bl.tokens = min(bl.tokens+bl.rate*now.Sub(bl.lastRefill).Seconds(), bl.rate)
		bl.lastRefill = now
		if bl.tokens >= 1 {
			granted := int(min(float64(want), bl.tokens))
			bl.tokens -= float64(granted)
			bl.mu.Unlock()
			return granted
		}
		bl.mu.Unlock()

		wait := time.Duration(float64(want) / bl.rate * float64(time.Second))
		time.Sleep(min(max(wait, time.Millisecond), ThrottleMaxWaitDuration))
	}
}

// refund returns granted bytes that were not transferred.
func (bl *bandwidthLimiter) refund(n int) {
	bl.mu.Lock()
	defer bl.mu.Unlock()
	bl.tokens += float64(n)
}

// ThrottledReader limits the bandwidth of an io.Reader
type ThrottledReader struct {
	reader  io.Reader
	limiter *bandwidthLimiter
}

// NewThrottledReader creates a ThrottledReader with a bandwidth of its own
func NewThrottledReader(reader io.Reader, bytesPerSec int64) *ThrottledReader {
	return &ThrottledReader{reader: reader, limiter: newBandwidthLimiter(bytesPerSec)}
}

// Read implements io.Reader with bandwidth throttling
func (tr *ThrottledReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	granted := tr.limiter.take(len(p))
	n, err := tr.reader.Read(p[:granted])
	if n < granted {
		tr.limiter.refund(granted - n)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, fmt.Errorf("read error: %w", err)
	}
	//nolint:wrapcheck // io.EOF is a sentinel value and should not be wrapped
	return n, err
}

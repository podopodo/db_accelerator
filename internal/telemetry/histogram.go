// Package telemetry keeps recent traffic measurements in memory for the console
// and for Prometheus. Its size is fixed; nothing is written to disk.
package telemetry

import (
	"math"
	"time"
)

// Buckets grow by a factor of about 1.41 from 16 microseconds to 13 minutes,
// so a percentile is usually a few percent off.
const (
	bucketCount = 52
	firstBound  = 16 * time.Microsecond
)

type histogram [bucketCount]uint32

// bucketOf returns the first bucket whose upper bound is not below duration.
// The last bucket takes everything longer.
// tags: metrics
func bucketOf(duration time.Duration) int {
	low, high := 0, bucketCount-1
	for low < high {
		middle := (low + high) / 2
		if duration > bounds[middle] {
			low = middle + 1
		} else {
			high = middle
		}
	}
	return low
}

var bounds = func() (values [bucketCount]time.Duration) {
	for index := range values {
		values[index] = time.Duration(float64(firstBound) * math.Pow(2, float64(index)/2))
	}
	return values
}()

// tags: metrics
func (h *histogram) add(other *histogram) {
	for index, count := range other {
		h[index] += count
	}
}

// quantile estimates the duration below which the given share of samples lies.
// longest is the largest sample and corrects the estimate in the last bucket.
// tags: metrics
func (h *histogram) quantile(share float64, longest time.Duration) time.Duration {
	var total uint64
	for _, count := range h {
		total += uint64(count)
	}
	if total == 0 {
		return 0
	}
	rank := share * float64(total)
	var seen float64
	for index, count := range h {
		if count == 0 {
			continue
		}
		if seen+float64(count) >= rank {
			lower, upper := time.Duration(0), min(bounds[index], longest)
			if index > 0 {
				lower = min(bounds[index-1], upper)
			}
			return lower + time.Duration((rank-seen)/float64(count)*float64(upper-lower))
		}
		seen += float64(count)
	}
	return longest
}

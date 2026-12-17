package domain

import "strconv"

// maxRetainedNotices bounds the durable notice ring. Terminal history remains
// the reconstruction source after a notice is evicted.
const maxRetainedNotices = 64

func utoa(v uint64) string {
	return strconv.FormatUint(v, 10)
}

package domain

import (
	"fmt"
	"strconv"
	"time"
)

func fromUnixNano(nanos int64) time.Time {
	return time.Unix(0, nanos).UTC()
}

func defaultString(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func quote(status any) string {
	return strconv.Quote(fmt.Sprint(status))
}

func itoa(v int) string {
	return strconv.Itoa(v)
}

func utoa(v uint64) string {
	return strconv.FormatUint(v, 10)
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

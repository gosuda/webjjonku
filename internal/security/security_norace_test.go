//go:build !race

package security

import "time"

const complexityMaxLatency = 300 * time.Millisecond

//go:build race

package security

import "time"

const complexityMaxLatency = 2 * time.Second

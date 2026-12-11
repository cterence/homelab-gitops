package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRunRejectsInvalidCIDR(t *testing.T) {
	tests := []struct {
		name string
		pod  string
		node string
	}{
		{"backslash typo in pod cidr", `10.244.0.0\16`, "192.168.1.0/24"},
		{"missing bits in pod cidr", "10.244.0.0", "192.168.1.0/24"},
		{"out of range bits", "10.244.0.0/33", "192.168.1.0/24"},
		{"junk tail in bits", "10.244.0.0/16x", "192.168.1.0/24"},
		{"missing node cidr", "10.244.0.0/16", "192.168.1.0"},
		{"junk tail in address", "10.244.0.0/16", "1.2.3.4.5/24"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// bounded so a missing fail-fast dials for a few seconds, not forever
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			err := run(ctx, "unused", "unused", tt.pod, tt.node, "unused", false)
			if !errors.Is(err, errUsage) {
				t.Fatalf("err = %v, want errUsage", err)
			}
		})
	}
}

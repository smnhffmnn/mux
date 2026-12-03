//go:build !notray

package main

import (
	"net/http"
	"strings"
	"testing"
)

// The connection test lives in the desktop build only, so CI (headless) does
// not run this: go test -run TestFirecrawlTestResult .
func TestFirecrawlTestResult(t *testing.T) {
	for _, tc := range []struct {
		status    int
		connected bool
		message   string
	}{
		{http.StatusOK, true, "Connected"},
		// A scrape the API accepted but could not finish still proves URL and key.
		{http.StatusRequestTimeout, true, "Connected"},
		{http.StatusTooManyRequests, true, "Connected"},
		{http.StatusUnauthorized, false, "check your API key"},
		{http.StatusPaymentRequired, false, "check your API key"},
		// v1 after the shutdown, or an instance that never served v2.
		{http.StatusGone, false, "No Firecrawl API v2"},
		{http.StatusNotFound, false, "No Firecrawl API v2"},
	} {
		got := firecrawlTestResult("fc", tc.status)
		if got.Connection != "fc" || got.Connected != tc.connected || !strings.Contains(got.Message, tc.message) {
			t.Errorf("HTTP %d: %+v — want connected=%v and %q in the message", tc.status, got, tc.connected, tc.message)
		}
	}
}

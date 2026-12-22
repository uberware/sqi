// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import "testing"

// lifetimePeakSupported reports whether [ProcMemory] returns a per-process
// lifetime peak; Linux keeps none for anonymous memory.
const lifetimePeakSupported = false

func TestParseStatusMemory(t *testing.T) {
	tests := []struct {
		name    string
		status  string
		want    uint64
		wantErr bool
	}{
		{"anon and swap", "Name:\tx\nVmRSS:\t 900 kB\nRssAnon:\t 300 kB\nRssFile:\t 500 kB\nVmSwap:\t 20 kB\n", 320, false},
		{"kernel thread has neither", "Name:\tkthreadd\nState:\tS\n", 0, false},
		{"malformed unit", "RssAnon:\t300 MB\n", 0, true},
		{"malformed number", "RssAnon:\tlots kB\n", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseStatusMemory([]byte(tt.status))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("got %d kB, want %d", got, tt.want)
			}
		})
	}
}

func TestParseProc(t *testing.T) {
	fields := make([]string, 30)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0], fields[statPPID], fields[statPGRP], fields[statStartTime] = "S", "10", "20", "12345"
	p, err := parseProc(7, fields)
	if err != nil {
		t.Fatal(err)
	}
	if p != (Proc{PID: 7, PPID: 10, PGID: 20, Start: 12345}) {
		t.Errorf("parseProc = %+v", p)
	}
	if _, err := parseProc(7, fields[:5]); err == nil {
		t.Error("short stat parsed")
	}
}

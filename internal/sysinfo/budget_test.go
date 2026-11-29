package sysinfo

import "testing"

func TestPlan(t *testing.T) {
	const gib = 1 << 30
	cases := []struct {
		name     string
		mem      Memory
		model    uint64
		wantCtx  int
		wantWarn bool
	}{
		{"roomy", Memory{Total: 64 * gib, Available: 48 * gib}, 5 * gib, 32768, false},
		{"16GB typical", Memory{Total: 16 * gib, Available: 9 * gib}, uint64(47 * gib / 10), 16384, false},
		{"tight", Memory{Total: 16 * gib, Available: 5 * gib}, uint64(47 * gib / 10), 4096, true},
		{"unknown", Memory{}, 5 * gib, 8192, false},
	}
	for _, c := range cases {
		b := Plan(c.mem, c.model, 10, false)
		if b.NumCtx != c.wantCtx || (b.Warning != "") != c.wantWarn {
			t.Errorf("%s: got ctx=%d warn=%q, want ctx=%d warn=%v", c.name, b.NumCtx, b.Warning, c.wantCtx, c.wantWarn)
		}
		if b.NumThread != 8 {
			t.Errorf("%s: threads=%d want 8", c.name, b.NumThread)
		}
	}
}

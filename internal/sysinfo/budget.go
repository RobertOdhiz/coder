package sysinfo

// Budget is the resource plan for one coder session.
type Budget struct {
	NumCtx    int    // context window to request from the model
	NumThread int    // CPU threads the model may use
	Warning   string // non-empty when the chosen model is tight on memory
}

// Headroom kept free on top of what other apps already use, so they can
// grow without the system swapping: 10% of RAM, at least 1.5 GiB.
const (
	ReserveFraction = 0.10
	MinReserve      = 3 << 29 // 1.5 GiB
)

// Plan picks a context size and thread count for a model of modelBytes on
// disk. The KV cache grows linearly with context, so on tight machines we
// shrink context rather than push the system into swap.
//
// The KV estimate is deliberately rough (~0.12 MiB/token for 7B-class
// models, scaled by model size); it only needs to be the right order of
// magnitude to keep us out of swap.
func Plan(mem Memory, modelBytes uint64, cpus int, loaded bool) Budget {
	b := Budget{NumThread: max(1, cpus-2)}
	if mem.Total == 0 {
		b.NumCtx = 8192
		return b
	}
	reserve := max(uint64(float64(mem.Total)*ReserveFraction), MinReserve)
	avail := mem.Available
	if loaded {
		// Model already resident in Ollama: its weights are counted as used.
		avail += modelBytes
	}
	var spare int64 = int64(avail) - int64(reserve) - int64(modelBytes)

	perToken := 0.12 * (1 << 20) * float64(modelBytes) / float64(4.7*(1<<30))
	if perToken < 32*1024 {
		perToken = 32 * 1024
	}
	for _, ctx := range []int{32768, 16384, 8192, 4096} {
		if float64(spare) >= perToken*float64(ctx) {
			b.NumCtx = ctx
			return b
		}
	}
	b.NumCtx = 4096
	b.Warning = "low free memory: the model may run slowly; close other apps or pick a smaller model"
	return b
}

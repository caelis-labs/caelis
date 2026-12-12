package history

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

func TestIndexCompleteWindowsAndInterleavedTurns(t *testing.T) {
	var index Index
	for n := range 40 {
		index.Observe(uint64(2*n), fmt.Sprint(n))
		index.Observe(uint64(2*n+1), fmt.Sprint(n))
	}
	for _, tc := range []struct {
		before uint64
		want   uint64
	}{{80, 48}, {48, 16}, {16, 0}} {
		if got := index.Start(tc.before, 16); got != tc.want {
			t.Fatalf("before %d: %d want %d", tc.before, got, tc.want)
		}
	}
	index.Observe(80, "1")
	if got := index.Start(81, 16); got != 2 {
		t.Fatalf("interleaved Turn prefix lost: %d", got)
	}
	if got := index.Start(80, 16); got != 48 {
		t.Fatalf("later append changed captured window: %d", got)
	}
}

func TestIndexWindowsMatchFullScan(t *testing.T) {
	random := rand.New(rand.NewPCG(11, 7))
	var index Index
	var ids []string
	for n := range 320 {
		id := fmt.Sprint(n)
		switch random.IntN(6) {
		case 0:
			id = ""
		case 1, 2:
			if n > 0 {
				id = ids[n-1-random.IntN(min(12, n))]
			}
		}
		ids = append(ids, id)
		index.Observe(uint64(3*n+1), id)
	}
	// Recompute every window from the captured prefix alone, including
	// cuts in a gap between records and cuts before the last append.
	for before := uint64(0); before <= uint64(3*len(ids)); before++ {
		first := make(map[string]uint64)
		var starts []uint64
		var prefix []string
		for n, id := range ids {
			pos := uint64(3*n + 1)
			if pos >= before {
				break
			}
			prefix = ids[:n+1]
			if _, seen := first[id]; id != "" && !seen {
				first[id] = pos
				starts = append(starts, pos)
			}
		}
		for _, count := range []int{-1, 0, 1, 2, 16, MaxTurns, MaxTurns + 1} {
			var want uint64
			if k := min(count, MaxTurns); k > 0 && len(starts) > k {
				want = starts[len(starts)-k]
				for n := len(prefix) - 1; n >= 0 && uint64(3*n+1) >= want; n-- {
					if prefix[n] != "" {
						want = min(want, first[prefix[n]])
					}
				}
			}
			if got := index.Start(before, count); got != want {
				t.Fatalf("before %d, count %d: got %d, want %d", before, count, got, want)
			}
		}
	}
}

func BenchmarkHistoryWindow(b *testing.B) {
	for _, size := range []int{100, 10000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			var index Index
			for n := range size {
				index.Observe(uint64(2*n), fmt.Sprint(n))
			}
			for b.Loop() {
				if start := index.Start(uint64(2*size), DefaultTurns); start != uint64(2*(size-DefaultTurns)) {
					b.Fatal(start)
				}
			}
		})
	}
}

func TestHistoryTokenPurposeAddressAndSource(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	p := Position{SessionID: "s", TaskID: "t", Source: "incarnation", Before: 120}
	token := Encode(secret, p)
	if got, err := Decode(secret, token, "s", "t"); err != nil || got != p {
		t.Fatalf("round trip %v %v", got, err)
	}
	for _, address := range [][2]string{{"other", "t"}, {"s", "other"}, {"s", ""}} {
		if _, err := Decode(secret, token, address[0], address[1]); err == nil {
			t.Fatal("foreign address accepted")
		}
	}
	if _, err := Decode(secret, token+"a", "s", "t"); err == nil {
		t.Fatal("modified token accepted")
	}
	if ValidateRequest("live", token, 16) == nil {
		t.Fatal("mixed direction accepted")
	}
	if Encode(secret, Position{SessionID: "s"}) != "" {
		t.Fatal("origin must terminate traversal")
	}
}

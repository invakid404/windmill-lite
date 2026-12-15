package harness

import (
	"strings"
	"testing"
)

// A platform reply with a body of MaxPlatformBody bytes and 8 KiB of
// headers fits its message, under a lowered limit and the default one's
// arithmetic, and the body is three quarters of what is left past the
// reserve.
func TestMaxPlatformBody(t *testing.T) {
	const limit = 1 << 20
	n := MaxPlatformBody(limit)
	if n <= 0 || n > (limit-platformReplyReserve)*3/4 {
		t.Fatalf("MaxPlatformBody(%d) is %d", limit, n)
	}
	reply := PlatformReply{ID: strings.Repeat("i", 64), Status: 502, Headers: map[string]string{"content-type": strings.Repeat("t", 8<<10)}, Body: make([]byte, n)}
	payload, err := Encode(reply)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(payload)) > limit {
		t.Errorf("a reply of %d body bytes takes %d bytes, over %d", n, len(payload), limit)
	}
	if got, want := MaxPlatformBody(0), (DefaultMaxMessage-platformReplyReserve)/4*3; got != want {
		t.Errorf("MaxPlatformBody(0) is %d, want %d", got, want)
	}
	if MaxPlatformBody(1) != 0 {
		t.Errorf("a limit below the reserve leaves %d", MaxPlatformBody(1))
	}
}

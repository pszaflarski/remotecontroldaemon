//go:build windows

package job

import (
	"testing"
	"unicode/utf16"
	"unsafe"
)

func TestEncodeUTF16EnvBlock(t *testing.T) {
	input := []string{
		"ZETA=last",
		"alpha=first",
		"RC_JOB_ID=20261202T120000Z",
		"BAD\x00KEY=skipme",
		"",
		"Path=C:\\Windows\\System32",
	}

	ptr, err := encodeUTF16EnvBlock(input)
	if err != nil {
		t.Fatalf("encodeUTF16EnvBlock returned error: %v", err)
	}
	if ptr == nil {
		t.Fatal("encodeUTF16EnvBlock returned nil pointer")
	}

	// Read back entries until the double-NUL terminator.
	var decoded []string
	var cur []uint16
	base := unsafe.Pointer(ptr)
	for i := uintptr(0); ; i++ {
		ch := *(*uint16)(unsafe.Add(base, i*2))
		if ch == 0 {
			if len(cur) == 0 {
				break
			}
			decoded = append(decoded, string(utf16.Decode(cur)))
			cur = cur[:0]
			continue
		}
		cur = append(cur, ch)
		if i > 4096 {
			t.Fatal("missing double-NUL terminator in UTF-16 env block")
		}
	}

	wantOrder := []string{
		"alpha=first",
		"Path=C:\\Windows\\System32",
		"RC_JOB_ID=20261202T120000Z",
		"ZETA=last",
	}
	if len(decoded) != len(wantOrder) {
		t.Fatalf("decoded %v (len %d), want %v (len %d)", decoded, len(decoded), wantOrder, len(wantOrder))
	}
	for i, w := range wantOrder {
		if decoded[i] != w {
			t.Fatalf("decoded[%d] = %q, want %q (all: %v)", i, decoded[i], w, decoded)
		}
	}
}

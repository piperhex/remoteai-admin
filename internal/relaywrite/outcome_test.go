package relaywrite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
)

func TestRefundRequiresExplicitPrewriteFailure(t *testing.T) {
	skipped := BeforeWrite(net.ErrClosed)
	if !IsNotAttempted(fmt.Errorf("deadline: %w", skipped)) || !errors.Is(skipped, net.ErrClosed) {
		t.Fatal("missing pre-write evidence or original error")
	}
	for _, err := range []error{nil, BeforeWrite(nil), context.Canceled, net.ErrClosed, io.ErrShortWrite,
		errors.Join(skipped, io.ErrUnexpectedEOF)} {
		if IsNotAttempted(err) {
			t.Fatalf("ambiguous failure incorrectly marked refundable: %v", err)
		}
	}
}

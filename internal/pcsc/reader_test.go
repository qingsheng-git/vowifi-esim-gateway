package pcsc

import (
	"context"
	"errors"
	"testing"

	"github.com/ElMostafaIdrassi/goscard"
	simcard "github.com/damonto/wwan-go/sim/card"
)

var _ simcard.Transmitter = (*Reader)(nil)

func TestOpenRejectsEmptyReaderName(t *testing.T) {
	tests := []struct {
		name      string
		reader    string
		wantError string
	}{
		{name: "empty", wantError: "opening reader: reader name is empty"},
		{name: "blank", reader: "   ", wantError: "opening reader: reader name is empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Open(context.Background(), tt.reader)
			if err == nil || err.Error() != tt.wantError {
				t.Fatalf("Open() error = %v, want %q", err, tt.wantError)
			}
		})
	}
}

func TestOperationsRespectCanceledContext(t *testing.T) {
	canceledCtx := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}

	t.Run("Open", func(t *testing.T) {
		_, err := Open(canceledCtx(), "reader")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Open() error = %v, want %v", err, context.Canceled)
		}
	})

	t.Run("ListReaders", func(t *testing.T) {
		_, err := ListReaders(canceledCtx())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ListReaders() error = %v, want %v", err, context.Canceled)
		}
	})

	t.Run("CheckPresence", func(t *testing.T) {
		online, present, err := CheckPresence(canceledCtx(), "reader")
		if online || present || !errors.Is(err, context.Canceled) {
			t.Fatalf("CheckPresence() = (%v, %v, %v), want (false, false, %v)", online, present, err, context.Canceled)
		}
	})
}

func TestClosedReaderRejectsTransmitAndIdempotentClose(t *testing.T) {
	r := &Reader{closed: true}
	if _, err := r.Transmit(context.Background(), []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x3F, 0x00}); err == nil {
		t.Fatal("Transmit() on closed reader = nil, want error")
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close() on already-closed reader = %v, want nil", err)
	}
}

func TestIORequestForProtocol(t *testing.T) {
	tests := []struct {
		name     string
		protocol goscard.SCardProtocol
		want     *goscard.SCardIORequest
		wantErr  bool
	}{
		{name: "t0", protocol: goscard.SCardProtocolT0, want: &goscard.SCardIoRequestT0},
		{name: "t1", protocol: goscard.SCardProtocolT1, want: &goscard.SCardIoRequestT1},
		{name: "unsupported", protocol: goscard.SCardProtocolRaw, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ioRequestForProtocol(tt.protocol)
			if tt.wantErr {
				if err == nil {
					t.Fatal("ioRequestForProtocol() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("ioRequestForProtocol() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("ioRequestForProtocol() = %p, want %p", got, tt.want)
			}
		})
	}
}

func TestErrorMatchers(t *testing.T) {
	if !isNoReadersError(errors.New("SCARD_E_NO_READERS_AVAILABLE")) {
		t.Fatal("expected SCARD_E_NO_READERS_AVAILABLE to match isNoReadersError")
	}
	if !isNoReadersError(errors.New("pcsc error 0x8010002e")) {
		t.Fatal("expected 0x8010002e to match isNoReadersError")
	}
	if isNoReadersError(errors.New("some other error")) {
		t.Fatal("unexpected match for unrelated error")
	}

	if !isReaderUnavailableError(errors.New("SCARD_E_UNKNOWN_READER")) {
		t.Fatal("expected SCARD_E_UNKNOWN_READER to match isReaderUnavailableError")
	}
	if !isReaderUnavailableError(errors.New("SCARD_E_READER_UNAVAILABLE (0x80100017)")) {
		t.Fatal("expected SCARD_E_READER_UNAVAILABLE to match isReaderUnavailableError")
	}
	if isReaderUnavailableError(errors.New("transient apdu error")) {
		t.Fatal("unexpected match for unrelated error")
	}
}

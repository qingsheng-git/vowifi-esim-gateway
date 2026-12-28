package pcsc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ElMostafaIdrassi/goscard"
)

// ErrReaderNotFound is returned when the requested PC/SC reader is not present.
var ErrReaderNotFound = errors.New("reader not found")

// Reader wraps a PC/SC smartcard connection and satisfies github.com/damonto/wwan-go/sim/card.Transmitter.
type Reader struct {
	mu     sync.Mutex
	ctx    *goscard.Context
	card   *goscard.Card
	ioSend *goscard.SCardIORequest
	closed bool
}

var pcscState struct {
	mu   sync.Mutex
	refs int
}

// ListReaders returns all PC/SC smartcard readers currently visible to the system.
func ListReaders(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("listing readers: %w", err)
	}
	pcscCtx, err := newContext()
	if err != nil {
		return nil, err
	}
	defer releasePCSCContext(pcscCtx)

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("listing readers: %w", err)
	}
	readers, _, err := pcscCtx.ListReaders(nil)
	if err != nil {
		return nil, fmt.Errorf("listing readers: %w", err)
	}
	return slices.Clone(readers), nil
}

// CheckPresence performs a zero-APDU PC/SC check for reader availability and card presence.
// It shares the package's refcounted PC/SC lifecycle so it never races with goscard.Initialize/Finalize.
func CheckPresence(ctx context.Context, readerName string) (readerOnline bool, cardPresent bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	pcscCtx, err := newContext()
	if err != nil {
		return false, false, err
	}
	defer releasePCSCContext(pcscCtx)

	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	readers, _, err := pcscCtx.ListReaders(nil)
	if err != nil {
		if isNoReadersError(err) {
			return false, false, nil
		}
		return false, false, err
	}

	readerName = strings.TrimSpace(readerName)
	if readerName == "" {
		switch len(readers) {
		case 0:
			return false, false, nil
		case 1:
			readerName = readers[0]
		default:
			return false, false, fmt.Errorf("multiple readers available")
		}
	}
	if !slices.Contains(readers, readerName) {
		return false, false, nil
	}

	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	states := []goscard.SCardReaderState{
		{
			Reader:       readerName,
			CurrentState: goscard.SCardStateUnaware,
		},
	}
	_, err = pcscCtx.GetStatusChange(goscard.NewTimeout(0), states)
	if err != nil {
		if isReaderUnavailableError(err) {
			return false, false, nil
		}
		return false, false, err
	}

	eventState := states[0].EventState
	if (eventState & (goscard.SCardStateUnknown | goscard.SCardStateUnavailable)) != 0 {
		return false, false, nil
	}
	if (eventState&goscard.SCardStatePresent) != 0 && (eventState&goscard.SCardStateMute) == 0 {
		return true, true, nil
	}
	return true, false, nil
}

// Open connects to the named PC/SC reader in shared T=0 mode.
func Open(ctx context.Context, readerName string) (*Reader, error) {
	readerName = strings.TrimSpace(readerName)
	if readerName == "" {
		return nil, errors.New("opening reader: reader name is empty")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("opening reader: %w", err)
	}

	pcscCtx, err := newContext()
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		releasePCSCContext(pcscCtx)
		return nil, fmt.Errorf("opening reader: %w", err)
	}
	readers, _, err := pcscCtx.ListReaders(nil)
	if err != nil {
		releasePCSCContext(pcscCtx)
		return nil, fmt.Errorf("listing readers: %w", err)
	}
	if !slices.Contains(readers, readerName) {
		releasePCSCContext(pcscCtx)
		return nil, fmt.Errorf("selecting %q: %w", readerName, ErrReaderNotFound)
	}

	if err := ctx.Err(); err != nil {
		releasePCSCContext(pcscCtx)
		return nil, fmt.Errorf("opening reader: %w", err)
	}
	card, _, err := pcscCtx.Connect(readerName, goscard.SCardShareShared, goscard.SCardProtocolT0)
	if err != nil {
		releasePCSCContext(pcscCtx)
		return nil, fmt.Errorf("connecting to %s: %w", readerName, err)
	}
	ioSend, err := ioRequestForProtocol(card.ActiveProtocol())
	if err != nil {
		_, _ = card.Disconnect(goscard.SCardLeaveCard)
		releasePCSCContext(pcscCtx)
		return nil, err
	}

	return &Reader{
		ctx:    &pcscCtx,
		card:   &card,
		ioSend: ioSend,
	}, nil
}

// Transmit sends a raw APDU command to the card and returns the response bytes.
func (r *Reader) Transmit(ctx context.Context, req []byte) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errors.New("transmitting APDU: reader is closed")
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	recv, _, err := r.card.Transmit(r.ioSend, req, nil)
	if err != nil {
		return nil, fmt.Errorf("transmitting APDU %X: %w", req, err)
	}
	return recv, nil
}

// Close disconnects the card handle and releases the PC/SC context.
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}

	var errs []error
	if err := r.disconnectCard(); err != nil {
		errs = append(errs, err)
	}
	if r.ctx != nil {
		if _, err := r.ctx.Release(); err != nil {
			errs = append(errs, fmt.Errorf("releasing pcsc context: %w", err))
		}
		r.ctx = nil
	}
	r.closed = true
	releasePCSC()
	return errors.Join(errs...)
}

func (r *Reader) disconnectCard() error {
	if r.card == nil {
		return nil
	}

	_, err := r.card.Disconnect(goscard.SCardLeaveCard)
	r.card = nil
	r.ioSend = nil
	if err != nil {
		return fmt.Errorf("disconnecting card: %w", err)
	}
	return nil
}

func newContext() (goscard.Context, error) {
	if err := acquirePCSC(); err != nil {
		return goscard.Context{}, err
	}

	ctx, _, err := goscard.NewContext(goscard.SCardScopeSystem, nil, nil)
	if err != nil {
		releasePCSC()
		return goscard.Context{}, fmt.Errorf("creating pcsc context: %w", err)
	}
	return ctx, nil
}

func releasePCSCContext(pcscCtx goscard.Context) {
	_, _ = pcscCtx.Release()
	releasePCSC()
}

func acquirePCSC() error {
	pcscState.mu.Lock()
	defer pcscState.mu.Unlock()

	if pcscState.refs == 0 {
		if err := goscard.Initialize(goscard.NewDefaultLogger(goscard.LogLevelNone)); err != nil {
			return fmt.Errorf("initializing pcsc: %w", err)
		}
	}
	pcscState.refs++
	return nil
}

func releasePCSC() {
	pcscState.mu.Lock()
	defer pcscState.mu.Unlock()

	if pcscState.refs == 0 {
		return
	}
	pcscState.refs--
	if pcscState.refs == 0 {
		goscard.Finalize()
	}
}

func ioRequestForProtocol(protocol goscard.SCardProtocol) (*goscard.SCardIORequest, error) {
	switch protocol {
	case goscard.SCardProtocolT0:
		return &goscard.SCardIoRequestT0, nil
	case goscard.SCardProtocolT1:
		return &goscard.SCardIoRequestT1, nil
	default:
		return nil, fmt.Errorf("unsupported active PC/SC protocol: %s", protocol.String())
	}
}

func isNoReadersError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "scard_e_no_readers_available") ||
		strings.Contains(lower, "0x8010002e") ||
		strings.Contains(lower, "no readers")
}

func isReaderUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if isNoReadersError(err) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "scard_e_unknown_reader") ||
		strings.Contains(lower, "0x80100009") ||
		strings.Contains(lower, "unknown reader") ||
		strings.Contains(lower, "scard_e_reader_unavailable") ||
		strings.Contains(lower, "0x80100017") ||
		strings.Contains(lower, "unavailable")
}

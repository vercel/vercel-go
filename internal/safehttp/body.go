package safehttp

import (
	"errors"
	"io"
)

type limitedBody struct {
	io.ReadCloser

	remaining int64
	terminal  error
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.terminal != nil || len(p) == 0 {
		return 0, b.terminal
	}
	if b.remaining > 0 {
		n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.remaining)])
		b.remaining -= int64(n)
		return n, err //nolint:wrapcheck // Keep io.Reader sentinel errors intact.
	}

	// Probe without exposing the extra byte. EOF exactly at the limit succeeds.
	var one [1]byte
	n, err := b.ReadCloser.Read(one[:])
	if n > 0 {
		if err == nil || errors.Is(err, io.EOF) {
			err = ErrResponseTooLarge
		} else {
			err = errors.Join(ErrResponseTooLarge, err)
		}
	}
	b.terminal = err
	return 0, err
}

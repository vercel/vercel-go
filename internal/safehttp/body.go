package safehttp

import (
	"errors"
	"io"
)

type limitedBody struct {
	io.Closer

	reader   io.LimitedReader
	terminal error
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.terminal != nil || len(p) == 0 {
		return 0, b.terminal
	}
	if b.reader.N > 0 {
		return b.reader.Read(p) //nolint:wrapcheck // Keep io.Reader sentinel errors intact.
	}

	// Probe without exposing the extra byte. EOF exactly at the limit succeeds.
	var one [1]byte
	n, err := b.reader.R.Read(one[:])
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

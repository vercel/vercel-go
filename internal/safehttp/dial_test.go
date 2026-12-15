package safehttp

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDialFallsBackAfterStalledAddress(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, resolutionKey{}, resolution{
			request: ctx, host: "example.org", port: "443",
			ips: []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("8.8.8.8")},
		})
		client, server := net.Pipe()
		defer func() {
			require.NoError(t, client.Close())
			require.NoError(t, server.Close())
		}()
		tr := &policyTransport{}
		tr.dial = func(attempt context.Context, _, address string) (net.Conn, error) {
			if address == "1.1.1.1:443" {
				<-attempt.Done()
				return nil, context.DeadlineExceeded
			}
			require.Equal(t, "8.8.8.8:443", address)
			require.NoError(t, attempt.Err())
			return client, nil
		}
		start := time.Now()
		conn, err := tr.dialValidated(ctx, "tcp", "example.org:443")
		require.NoError(t, err)
		require.Same(t, client, conn)
		require.Equal(t, 5*time.Second, time.Since(start))
	})
}

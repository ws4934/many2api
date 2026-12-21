package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
)

// ConnectionErrorCode never returns raw errors, which can contain
// credentials, certificates, proxy addresses and request parameters.
func ConnectionErrorCode(err error) string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var network net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.As(err, &dns):
		return "dns_failed"
	case errors.As(err, &cert):
		return "tls_failed"
	}
	var connect *ProxyConnectError
	var op *net.OpError
	var record tls.RecordHeaderError
	switch {
	case errors.As(err, &connect):
		return "connect_" + strconv.Itoa(connect.StatusCode)
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "unreachable"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "reset"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	case errors.As(err, &record):
		return "tls_protocol"
	case errors.As(err, &op) && op.Op == "socks connect" && op.Err != nil:
		// x/net/socks exposes these as plain errors inside net.OpError.
		switch op.Err.Error() {
		case "username/password authentication failed", "invalid username/password":
			return "socks_auth"
		case "no acceptable authentication methods":
			return "socks_method"
		}
		if strings.HasPrefix(op.Err.Error(), "unexpected protocol version ") {
			return "socks_protocol"
		}
		return "socks_failed"
	}
	return ""
}

package register

import (
	"context"
	"net"
)

// HasProxy distinguishes older zero-valued direct snapshots from a
// selected profile whose encrypted address is missing.
func (reg *RegistrationState) HasProxy() bool {
	if route := reg.TaskProxy; route != nil {
		return route.EncryptedProxyURL != "" || (route.GroupID != "" && route.GroupID != "direct")
	}
	return reg.EgressNodeID != 0
}

// MailboxDialer keeps the mailbox transport independent from the account's
// cookies and headers. Resolve on first use, after proxy preflight has finished
// choosing a route, not when the provider is created.
func (r *Registrar) MailboxDialer(reg *RegistrationState) func(context.Context, string, string) (net.Conn, error) {
	if !reg.HasProxy() {
		return nil
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		lease, err := r.acquire(ctx, reg)
		if err != nil {
			return nil, err
		}
		defer lease.Release()
		return lease.DialProxy(ctx, network, address)
	}
}

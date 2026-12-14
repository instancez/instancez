package preflight

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RealtimeGatewayCheck reports the remote gateway URL, or fails when several in-process gateways are live without a shared secret.
func RealtimeGatewayCheck(lookup func(string) string, liveGateways func() (int, error)) Check {
	return func() Result {
		const name = "realtime gateway"
		if u := strings.TrimSpace(lookup("INSTANCEZ_REALTIME_GATEWAY_URL")); u != "" {
			if strings.TrimSpace(lookup("INSTANCEZ_REALTIME_GATEWAY_SECRET")) == "" {
				return Result{Name: name, OK: false, Detail: "remote gateway " + u + " but no gateway secret is set",
					FixHint: "set INSTANCEZ_REALTIME_GATEWAY_SECRET to the secret the gateway derives for this host"}
			}
			return Result{Name: name, OK: true, Detail: "remote gateway " + u}
		}
		if liveGateways == nil {
			return Result{Name: name, OK: true, Detail: "in-process"}
		}
		n, err := liveGateways()
		if err != nil {
			return Result{Name: name, OK: true, Detail: "in-process (gateway table not readable yet)"}
		}
		if n > 1 && lookup("INSTANCEZ_REALTIME_GATEWAY_SECRET") == "" {
			return Result{
				Name: name, OK: false,
				Detail:  fmt.Sprintf("%d in-process gateways are live and no gateway secret is set", n),
				FixHint: "set the same INSTANCEZ_REALTIME_GATEWAY_SECRET on every serve replica, or INSTANCEZ_REALTIME_GATEWAY_URL for a remote gateway",
			}
		}
		return Result{Name: name, OK: true, Detail: fmt.Sprintf("in-process, %d live gateway(s)", n)}
	}
}

// LiveGatewayCount counts unexpired rows in realtime.gateways.
func LiveGatewayCount(dsn string) func() (int, error) {
	return func() (int, error) {
		ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
		defer cancel()
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			return 0, err
		}
		defer pool.Close()
		var n int
		err = pool.QueryRow(ctx, `SELECT count(*) FROM realtime.gateways WHERE lease_expires > now()`).Scan(&n)
		return n, err
	}
}

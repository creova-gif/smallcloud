# CP edge — the only site on this Caddy. The workload daemon owns a
# separate Caddy (caddy-apps, host networking) because its route-table
# /load replaces the entire config.
#
# Two listeners:
#   :80   — plaintext catch-all for loopback staging. The daemon's
#           cloud-link requires https outside literal loopback hosts,
#           so the data path uses http://localhost:<CP_HTTP_PORT>.
#           REMOVE this block for a real-domain deployment (it would
#           break ACME http-01 and serve cleartext).
#   {$CP_DOMAIN} — TLS with the self-signed cert from ./gen-certs.sh
#           (optional console access; browsers warn either way on
#           *.localhost internal certs).

:80 {
	reverse_proxy smallcloud-cp:9100 {
		health_uri /healthz
		health_interval 10s
		health_timeout 3s
	}
}

{$CP_DOMAIN} {
	tls /etc/caddy-certs/cp.crt /etc/caddy-certs/cp.key

	encode zstd gzip

	header {
		X-Content-Type-Options "nosniff"
		X-Frame-Options "DENY"
		Referrer-Policy "strict-origin-when-cross-origin"
		-Server
	}

	reverse_proxy smallcloud-cp:9100 {
		health_uri /healthz
		health_interval 10s
		health_timeout 3s
	}
}

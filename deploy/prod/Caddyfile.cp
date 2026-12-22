# CP edge — the only site on this Caddy. Real ACME certs via HTTP-01
# (port 80 must be reachable from the internet for issuance/renewal).
# The workload daemon owns a separate Caddy on each node because its
# route-table /load replaces the entire config.

{$CP_DOMAIN} {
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

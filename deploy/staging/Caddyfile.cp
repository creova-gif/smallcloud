# CP edge — the only site on this Caddy. The workload daemon owns a
# separate Caddy (caddy-apps) because its route-table /load replaces the
# entire config.

{$CP_DOMAIN} {
	encode zstd gzip

	header {
		X-Content-Type-Options "nosniff"
		X-Frame-Options "DENY"
		Referrer-Policy "strict-origin-when-cross-origin"
		Strict-Transport-Security "max-age=31536000; includeSubDomains"
		-Server
	}

	reverse_proxy smallcloud-cp:9100 {
		health_uri /healthz
		health_interval 10s
		health_timeout 3s
	}
}

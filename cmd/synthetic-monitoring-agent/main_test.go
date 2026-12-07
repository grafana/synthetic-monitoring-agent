package main

import (
	"bytes"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/grafana/synthetic-monitoring-agent/internal/cache"
	"github.com/grafana/synthetic-monitoring-agent/internal/feature"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestValidateCIDRs(t *testing.T) {
	testcases := map[string]struct {
		input   string
		wantErr bool
	}{
		"empty":           {input: ""},
		"single":          {input: "10.0.0.0/8"},
		"multiple":        {input: "10.0.0.0/8,127.0.0.0/8"},
		"ipv6":            {input: "10.0.0.0/8,fd00::/8"},
		"whitespace":      {input: "  ", wantErr: true},
		"spaces":          {input: "10.0.0.0/8, 127.0.0.0/8", wantErr: true},
		"invalid":         {input: "10.0.0.0/8,not-a-cidr", wantErr: true},
		"empty entry":     {input: "10.0.0.0/8,,127.0.0.0/8", wantErr: true},
		"space separated": {input: "10.0.0.0/8 127.0.0.0/8", wantErr: true},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			err := validateCIDRs(tc.input)
			if tc.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
		})
	}
}

// Deployments may still pass -features protocol-secrets after the flag
// was removed: the hint must be a warning, so it shows at the default log
// level, and must skip k6, which run enables by default.
func TestDeprecatedFeatureHints(t *testing.T) {
	features := feature.NewCollection()
	require.NoError(t, features.Set("k6,protocol-secrets"))

	var out bytes.Buffer

	notifyAboutDeprecatedFeatureFlags(features, zerolog.New(&out))

	require.Contains(t, out.String(), `"level":"warn"`)
	require.Contains(t, out.String(), "the `protocol-secrets` feature is now permanently enabled")
	require.NotContains(t, out.String(), "the `k6` feature")
}

func TestMemcachedTLSFlags(t *testing.T) {
	const wantErr = "-memcached-tls-* flags require -memcached-tls"

	testcases := map[string]struct {
		input   memcachedTLSFlags
		want    *cache.MemcachedTLSConfig
		wantErr bool
	}{
		"disabled":                {input: memcachedTLSFlags{}},
		"CA file without TLS":     {input: memcachedTLSFlags{CAFile: "ca.crt"}, wantErr: true},
		"cert file without TLS":   {input: memcachedTLSFlags{CertFile: "client.crt"}, wantErr: true},
		"key file without TLS":    {input: memcachedTLSFlags{KeyFile: "client.key"}, wantErr: true},
		"server name without TLS": {input: memcachedTLSFlags{ServerName: "cache.example.com"}, wantErr: true},
		"enabled without options": {input: memcachedTLSFlags{Enabled: true}, want: &cache.MemcachedTLSConfig{}},
		"enabled with all options": {
			input: memcachedTLSFlags{
				Enabled:    true,
				CAFile:     "ca.crt",
				CertFile:   "client.crt",
				KeyFile:    "client.key",
				ServerName: "cache.example.com",
			},
			want: &cache.MemcachedTLSConfig{
				CAFile:     "ca.crt",
				CertFile:   "client.crt",
				KeyFile:    "client.key",
				ServerName: "cache.example.com",
			},
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			got, err := tc.input.config()
			if tc.wantErr {
				require.EqualError(t, err, wantErr)
				require.Nil(t, got)

				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// The flag check must run before anything that needs a working environment,
// so a half-configured agent fails at startup instead of running plaintext.
func TestRunRejectsMemcachedTLSOptionsWithoutTLS(t *testing.T) {
	err := run([]string{"synthetic-monitoring-agent", "-enable-auto-memlimit=false", "-memcached-tls-ca-file=ca.crt"}, io.Discard)
	require.EqualError(t, err, "-memcached-tls-* flags require -memcached-tls")
}

func TestSetupCacheMemcachedTLS(t *testing.T) {
	logger := zerolog.New(io.Discard)
	servers := []string{"127.0.0.1:11211"}

	t.Run("without TLS", func(t *testing.T) {
		c, err := setupCache(t.Context(), cache.KindMemcached, servers, nil, 10, time.Minute, &logger)
		require.NoError(t, err)
		require.IsType(t, &cache.MemcachedClient{}, c)
	})

	t.Run("TLS configuration reaches the client", func(t *testing.T) {
		tlsConfig := &cache.MemcachedTLSConfig{CAFile: filepath.Join(t.TempDir(), "missing.crt")}

		c, err := setupCache(t.Context(), cache.KindMemcached, servers, tlsConfig, 10, time.Minute, &logger)
		require.ErrorContains(t, err, "memcached TLS configuration")
		require.Nil(t, c)
	})
}

func TestSetupCacheMemcachedTLSIgnored(t *testing.T) {
	const warning = "-memcached-tls is set but the memcached cache is not in use; TLS settings are ignored"

	testcases := map[string]struct {
		cacheType cache.Kind
		servers   []string
		want      cache.Cache
	}{
		"local":                     {cacheType: cache.KindLocal, servers: []string{"127.0.0.1:11211"}, want: &cache.Local{}},
		"noop":                      {cacheType: cache.KindNoop, servers: []string{"127.0.0.1:11211"}, want: &cache.Noop{}},
		"auto without servers":      {cacheType: cache.KindAuto, want: &cache.Local{}},
		"memcached without servers": {cacheType: cache.KindMemcached, want: &cache.Local{}},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer

			logger := zerolog.New(&out)

			c, err := setupCache(t.Context(), tc.cacheType, tc.servers, &cache.MemcachedTLSConfig{}, 10, time.Minute, &logger)
			require.NoError(t, err)
			require.IsType(t, tc.want, c)
			require.Contains(t, out.String(), warning)
		})
	}

	t.Run("no warning when memcached is used", func(t *testing.T) {
		var out bytes.Buffer

		logger := zerolog.New(&out)

		c, err := setupCache(t.Context(), cache.KindMemcached, []string{"127.0.0.1:11211"}, &cache.MemcachedTLSConfig{}, 10, time.Minute, &logger)
		require.NoError(t, err)
		require.IsType(t, &cache.MemcachedClient{}, c)
		require.NotContains(t, out.String(), warning)
	})
}

func TestAPITokenFromEnv(t *testing.T) {
	testcases := map[string]struct {
		flag, smAgentEnv, apiEnv string
		expected                 Secret
	}{
		"flag wins":                           {flag: "from-flag", smAgentEnv: "from-sm-env", apiEnv: "from-api-env", expected: "from-flag"},
		"SM_AGENT_API_TOKEN before API_TOKEN": {smAgentEnv: "from-sm-env", apiEnv: "from-api-env", expected: "from-sm-env"},
		"API_TOKEN as last resort":            {apiEnv: "from-api-env", expected: "from-api-env"},
		"trailing newline from a file":        {apiEnv: "from-api-env\n", expected: "from-api-env"},
		"surrounding whitespace":              {smAgentEnv: " \tfrom-sm-env\r\n", expected: "from-sm-env"},
		"whitespace-only is empty":            {apiEnv: "\n", expected: ""},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SM_AGENT_API_TOKEN", tc.smAgentEnv)
			t.Setenv("API_TOKEN", tc.apiEnv)
			require.Equal(t, tc.expected, apiToken(Secret(tc.flag)))
		})
	}
}

func TestRunRejectsWhitespaceOnlyAPIToken(t *testing.T) {
	t.Setenv("SM_AGENT_API_TOKEN", "")
	t.Setenv("API_TOKEN", "\n")

	err := run([]string{"synthetic-monitoring-agent", "-enable-auto-memlimit=false"}, io.Discard)
	require.EqualError(t, err, "invalid API token")
}

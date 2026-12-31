package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBrowserSSH(t *testing.T) {
	const base = `identity: {key: zab.key, cert: zab.crt}
cloudflare: {teamDomain: team.cloudflareaccess.com, audTags: [ssh]}
`
	for _, tc := range []struct {
		name, config string
		valid        bool
	}{
		{"default embedded mode", "", true},
		{"explicit loopback listener", "browserSSH: {port: 8080, hostname: ssh.example.org, service: admin-ssh}", true},
		{"no port", "browserSSH: {hostname: ssh.example.org, service: admin-ssh}", false},
		{"no service", "browserSSH: {port: 8080, hostname: ssh.example.org}", false},
		{"wildcard", "browserSSH: {port: 8080, hostname: '*.example.org', service: admin-ssh}", false},
		{"no host", "browserSSH: {port: 8080, service: admin-ssh}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, t.TempDir(), base+tc.config))
			require.NoError(t, err)
			if tc.valid {
				require.NoError(t, cfg.Validate())
			} else {
				require.Error(t, cfg.Validate())
			}
		})
	}
}

func TestBrowserSSHRejectsEmbeddedToken(t *testing.T) {
	cfg, err := Load(writeConfig(t, t.TempDir(), `identity: {key: zab.key, cert: zab.crt}
cloudflare: {teamDomain: team.cloudflareaccess.com, audTags: [ssh], tunnelTokenFile: tunnel.token}
browserSSH: {port: 8080, hostname: ssh.example.org, service: admin-ssh}
`))
	require.NoError(t, err)
	require.ErrorContains(t, cfg.Validate(), "tunnelTokenFile")
}

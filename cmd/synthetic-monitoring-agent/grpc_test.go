package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

func TestCredsGetRequestMetadata(t *testing.T) {
	c := creds{Token: "test-token", Instance: "test-instance"}

	md, err := c.GetRequestMetadata(t.Context())
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"authorization":                          "Bearer test-token",
		synthetic_monitoring.AgentInstanceHeader: "test-instance",
	}, md)
}

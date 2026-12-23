package native

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExpand(t *testing.T) {
	vars := map[string]string{"a": "${secrets.k}", "b": "x${a}"}

	for name, tc := range map[string]struct{ in, want, err string }{
		"inserted value is not scanned again": {in: "${a}${b}", want: "${secrets.k}x${a}"},
		"secret reference stays text":         {in: "${secrets.k}-${b}", want: "${secrets.k}-x${a}"},
		"variable inside a secret reference":  {in: "${secrets.${b}}", want: "${secrets.x${a}}"},
		"invalid names stay text":             {in: "${my-var}${1a}$${b}$", want: "${my-var}${1a}$x${a}$"},
		"non UTF-8 bytes are kept":            {in: "\xff${b}\xfe", want: "\xffx${a}\xfe"},
		"undefined variable":                  {in: "${secrets.k}${nope}", err: "variable is not defined: nope"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := expand(tc.in, vars)
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

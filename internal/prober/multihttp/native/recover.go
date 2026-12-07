package native

import (
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/rs/zerolog"
)

var errInternal = errors.New("internal error")

// logPanic writes a recovered panic to the operator log. The value goes in only when it is a
// runtime error, as a library can put body or setting text into another value.
func logPanic(l zerolog.Logger, v any) {
	text := fmt.Sprintf("%T", v)
	if err, ok := v.(runtime.Error); ok {
		text = err.Error()
	}

	l.Error().Str("panic", text).Bytes("stack", debug.Stack()).Msg("multihttp run panicked")
}

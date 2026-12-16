//go:build !cgo

package metrics

import (
	"os"

	"github.com/jimyag/log"
)

func startTrace(*Ping) {
	log.Error().Msg("trace_interval requires a macOS build with CGO and libpcap")
	os.Exit(1)
}

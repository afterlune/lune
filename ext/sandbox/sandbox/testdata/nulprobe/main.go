// Command nulprobe records whether this process can open the OS null device.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: nulprobe REPORT")
		os.Exit(2)
	}
	report := struct {
		Device string `json:"device"`
		Opened bool   `json:"opened"`
		Code   uint64 `json:"errorCode"`
		Error  string `json:"error,omitempty"`
	}{Device: os.DevNull}
	f, err := os.Open(os.DevNull)
	if err == nil {
		report.Opened = true
		_ = f.Close()
	} else {
		report.Error = err.Error()
		var errno syscall.Errno
		if errors.As(err, &errno) {
			report.Code = uint64(errno)
		}
	}
	data, err := json.Marshal(report)
	if err == nil {
		err = os.WriteFile(os.Args[1], append(data, '\n'), 0600)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

//go:build !unix

package worker

func syncDir(string) error { return nil }

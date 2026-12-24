//go:build !unix

package testenv

func clearSharedWriteUmask() {}

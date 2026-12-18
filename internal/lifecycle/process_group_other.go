//go:build !unix

package lifecycle

func temporaryGroupAlive(int) (bool, error) { return false, nil }

const temporaryGroupSupported = false

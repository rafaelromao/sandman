//go:build !linux && !darwin

package socketpath

import "errors"

func peerUID(int) (int, error) { return 0, errors.ErrUnsupported }

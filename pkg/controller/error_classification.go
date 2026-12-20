package controller

import (
	"errors"
	"fmt"
)

var (
	errDefinitiveResolution     = errors.New("definitive resolution error")
	errGatewayTargetUnavailable = errors.New("gateway target unavailable")
)

// classifiedError marks an error as belonging to a controller-level class while
// preserving the underlying error chain.
type classifiedError struct {
	marker error
	err    error
}

func (e *classifiedError) Error() string        { return e.err.Error() }
func (e *classifiedError) Unwrap() error        { return e.err }
func (e *classifiedError) Is(target error) bool { return target == e.marker }

func classifyError(marker error, format string, args ...any) error {
	return &classifiedError{marker: marker, err: fmt.Errorf(format, args...)}
}

func classifyWrappedError(marker error, err error) error {
	return &classifiedError{marker: marker, err: err}
}

func gatewayTargetUnavailable(format string, args ...any) error {
	return classifyError(errGatewayTargetUnavailable, format, args...)
}

func isGatewayTargetUnavailable(err error) bool {
	return errors.Is(err, errGatewayTargetUnavailable)
}

func definitiveResolutionError(format string, args ...any) error {
	return classifyError(errDefinitiveResolution, format, args...)
}

func isDefinitiveResolutionError(err error) bool {
	return errors.Is(err, errDefinitiveResolution)
}

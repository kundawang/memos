// Package objectio holds the object-stream types every storage driver shares.
// It is a leaf package: the concrete backends and the driver registry both
// depend on it, while it depends on neither of them.
package objectio

import (
	"io"

	"github.com/pkg/errors"
)

// ErrRangeNotSatisfiable reports a ranged read whose byte range falls outside
// the object, so HTTP handlers can answer 416 instead of 500.
var ErrRangeNotSatisfiable = errors.New("requested range not satisfiable")

// RangeNotSatisfiableError carries response metadata for an unsatisfied range.
type RangeNotSatisfiableError struct {
	ContentRange string
}

func (*RangeNotSatisfiableError) Error() string {
	return ErrRangeNotSatisfiable.Error()
}

func (*RangeNotSatisfiableError) Unwrap() error {
	return ErrRangeNotSatisfiable
}

// ObjectStream is object content with the metadata needed to answer HTTP
// range requests.
type ObjectStream struct {
	Body io.ReadCloser
	// ContentLength is the number of bytes in Body, or -1 when unknown.
	ContentLength int64
	// ContentRange echoes the backend's Content-Range header for partial reads;
	// empty when the whole object is returned.
	ContentRange string
}

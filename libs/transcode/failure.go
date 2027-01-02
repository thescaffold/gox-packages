package transcode

import (
	"context"
	"errors"
	"strings"

	"github.com/thescaffold/gox-packages/libs/blobs/images"
	"github.com/thescaffold/gox-packages/libs/blobs/objectstore"
	"github.com/thescaffold/gox-packages/libs/blobs/tool"
)

// Failure codes.
const (
	FailUnsupported = "unsupported"    // not a file of this kind
	FailDamaged     = "damaged"        // it is, but it cannot be read
	FailProtected   = "protected"      // a password is needed
	FailTooLarge    = "too_large"      // bytes, pixels or output
	FailTooLong     = "too_long"       // a longer recording than allowed
	FailTimeout     = "timeout"        // the conversion took too long
	FailMissing     = "source_missing" // the source object is gone
	FailInternal    = "internal"       // not the file's fault
)

// failure is an error whose reason can be shown to the uploader. The cause is
// for the log only: a tool's own words may quote the file.
type failure struct {
	code, reason string
	cause        error
	retry        bool
}

func (f *failure) Error() string {
	if f.cause != nil {
		return "transcode: " + f.code + ": " + f.cause.Error()
	}
	return "transcode: " + f.code + ": " + f.reason
}
func (f *failure) Unwrap() error { return f.cause }

func fail(code, reason string, cause error) error {
	return &failure{code: code, reason: reason, cause: cause}
}

func damaged(cause error) error {
	return fail(FailDamaged, "The file could not be read. It may be damaged or incomplete.", cause)
}

func internal(cause error) *failure {
	return &failure{code: FailInternal, reason: "Something went wrong on our side while converting the file.", cause: cause, retry: true}
}

// classify gives any error a code, a reason and whether trying again can help.
func classify(err error) *failure {
	var f *failure
	if errors.As(err, &f) {
		return f
	}
	var exit *tool.ExitError
	switch {
	case errors.Is(err, images.ErrUnsupported):
		return &failure{code: FailUnsupported, reason: "This is not a JPEG, PNG, GIF or WebP picture.", cause: err}
	case errors.Is(err, images.ErrTooLarge):
		return &failure{code: FailTooLarge, reason: "The picture is too large.", cause: err}
	case errors.Is(err, images.ErrCorrupt):
		return &failure{code: FailDamaged, reason: "The picture could not be read. It may be damaged or incomplete.", cause: err}
	case errors.Is(err, tool.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return &failure{code: FailTimeout, reason: "Converting the file took too long.", cause: err}
	case errors.Is(err, tool.ErrOutputTooLarge):
		return &failure{code: FailTooLarge, reason: "The converted file would be too large.", cause: err}
	case errors.Is(err, objectstore.ErrNotFound):
		return &failure{code: FailMissing, reason: "The uploaded file no longer exists.", cause: err}
	case errors.As(err, &exit) && exit.Signal == "" && !strings.Contains(exit.Output, "No space left"):
		return &failure{code: FailDamaged, reason: "The file could not be read. It may be damaged or incomplete.", cause: err}
	}
	// Killed (memory), a missing tool, storage or the database: another try, or
	// another worker, may do it.
	return internal(err)
}

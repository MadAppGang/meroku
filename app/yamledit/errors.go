package yamledit

import "fmt"

// AmbiguousError says that the data of the document itself is in doubt: a
// duplicate key, several documents, a root that is not a map, text that does
// not parse, or two list entries with the identity being changed. Such a
// document must not be rewritten either, because data would be dropped.
type AmbiguousError struct {
	Reason string
	Line   int // 0 when unknown
}

func (e *AmbiguousError) Error() string { return withLine(e.Reason, e.Line) }

// UnsupportedError says that the data is clear but its bytes cannot be edited
// safely.
type UnsupportedError struct {
	Reason string
	Line   int // 0 when unknown
}

func (e *UnsupportedError) Error() string { return withLine(e.Reason, e.Line) }

// PathError says that an edit does not fit the document or another edit of the
// same call.
type PathError struct {
	Path   Path
	Reason string
}

func (e *PathError) Error() string { return fmt.Sprintf("%s: %s", e.Path, e.Reason) }

// ChangedError says that a file no longer has the content an edit was made from.
type ChangedError struct {
	Path string
}

func (e *ChangedError) Error() string {
	return fmt.Sprintf("%s was changed by another program since it was read", e.Path)
}

func withLine(reason string, line int) string {
	if line == 0 {
		return reason
	}
	return fmt.Sprintf("line %d: %s", line, reason)
}

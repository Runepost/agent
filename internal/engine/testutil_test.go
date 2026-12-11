package engine

import (
	"time"

	"github.com/runepost/agent/internal/source"
)

func sourceComment(author, body string, at time.Time) source.Comment {
	return source.Comment{ID: body, Author: author, Body: body, At: at}
}

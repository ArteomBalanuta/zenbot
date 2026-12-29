package service

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"time"
)

// ImageService makes one image at a time for its room and hosts it on catbox.
type ImageService struct {
	HTTP              *http.Client // nil uses a client of its own
	GenerationURL     string
	UploadURL         string
	Token             string
	GenerationTimeout time.Duration // zero means 120 s
	UploadTimeout     time.Duration // zero means 60 s
	busy              atomic.Bool
}

// Configured reports whether a token is set.
func (s *ImageService) Configured() bool { return false }

// TryStart claims the room's only slot; release may be called more than once.
func (s *ImageService) TryStart() (release func(), ok bool) { return func() {}, false }

// Create returns a validated https://files.catbox.moe/ URL.
func (s *ImageService) Create(ctx context.Context, prompt string) (string, error) {
	return "", errors.New("image service is not implemented")
}

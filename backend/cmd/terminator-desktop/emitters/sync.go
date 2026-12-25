package emitters

import (
	"terminator-desktop/backend/internal/services/sync"

	"github.com/wailsapp/wails/v3/pkg/application"
)

type WailsSyncEmitter struct {
	queue *eventQueue
}

type SyncErrorPayload struct {
	Err string `json:"error"`
}

const (
	SyncStatusEvent           = "sync:status"
	SyncUpdatesAvailableEvent = "sync:updates-available"
	SyncErrorEvent            = "sync:error"
)

func NewWailsSyncEmitter(app *application.App) *WailsSyncEmitter {
	return &WailsSyncEmitter{queue: newWailsEventQueue(app)}
}

func (e *WailsSyncEmitter) EmitStatus(status sync.SyncStatus) {
	e.queue.enqueue(SyncStatusEvent, status)
}

func (e *WailsSyncEmitter) EmitUpdatesAvailable() {
	e.queue.enqueue(SyncUpdatesAvailableEvent, true)
}

func (e *WailsSyncEmitter) EmitSyncError(err error) {
	payload := SyncErrorPayload{
		Err: err.Error(),
	}

	e.queue.enqueue(SyncErrorEvent, payload)
}

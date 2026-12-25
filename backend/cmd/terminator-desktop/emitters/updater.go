package emitters

import "github.com/wailsapp/wails/v3/pkg/application"

const (
	UpdaterProgressEvent = "updater:progress"
)

type WailsUpdaterEmitter struct {
	queue *eventQueue
}

func NewWailsUpdaterEmitter(app *application.App) *WailsUpdaterEmitter {
	return &WailsUpdaterEmitter{queue: newWailsEventQueue(app)}
}

func (e *WailsUpdaterEmitter) EmitProgress(percent uint) {
	e.queue.enqueue(UpdaterProgressEvent, percent)
}

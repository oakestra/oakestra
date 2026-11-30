package progress

import (
	"context"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"
)

const displayDelay = 150 * time.Millisecond

// Track wraps a reader with a transfer display when stderr is a terminal.
func Track(label string) func(context.Context, io.Reader, int64) (io.Reader, func()) {
	return func(ctx context.Context, source io.Reader, totalBytes int64) (io.Reader, func()) {
		output := os.Stderr
		if totalBytes == 0 || !term.IsTerminal(output.Fd()) {
			return source, nil
		}

		readDone := make(chan struct{})
		onReadEnd := sync.OnceFunc(func() { close(readDone) })
		reader := &countingReader{source: source, onReadEnd: onReadEnd}

		viewDone := make(chan struct{})
		go func() {
			defer close(viewDone)
			showTransfer(ctx, output, label, totalBytes, reader.bytesRead.Load, readDone)
		}()

		return reader, func() {
			onReadEnd()
			<-viewDone
		}
	}
}

type countingReader struct {
	source    io.Reader
	bytesRead atomic.Int64
	onReadEnd func()
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.source.Read(p)
	r.bytesRead.Add(int64(n))
	if err != nil {
		r.onReadEnd()
	}
	return n, err
}

func showTransfer(ctx context.Context, output io.Writer, label string, totalBytes int64, bytesRead func() int64, readDone <-chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-readDone:
		return
	case <-time.After(displayDelay):
	}

	viewCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	model := newTransferView(viewCtx, label, totalBytes, bytesRead, readDone)
	program := tea.NewProgram(model, tea.WithOutput(output), tea.WithInput(nil), tea.WithoutSignalHandler())
	// Terminal rendering is optional. The caller receives the result of the transfer.
	_, _ = program.Run()
}

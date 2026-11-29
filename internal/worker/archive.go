package worker

import (
	"context"
	"errors"
	"io"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// writeProducedArchive streams an archive to the encrypted repository. It returns a payload for
// commit only after the producer and the upload both succeed.
func (j *Job) writeProducedArchive(ctx context.Context, begin broker.BeginAnswer, recipients []age.Recipient, format string, produce func(context.Context, io.Writer) error) (repository.Payload, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan error, 1)
	go func() {
		err := produce(ctx, writer)
		_ = writer.CloseWithError(err)
		done <- err
	}()
	payload, writeErr := repository.Write(ctx, reader, recipients, j.uploader(begin), begin.PartSize, format)
	if writeErr != nil {
		cancel()
		_ = reader.Close()
	}
	produceErr := <-done
	switch {
	case writeErr != nil && produceErr != nil && errors.Is(writeErr, produceErr):
		// The repository read the producer error from the pipe.
		return repository.Payload{}, produceErr
	case writeErr != nil:
		return repository.Payload{}, at("write", writeErr)
	case produceErr != nil:
		return repository.Payload{}, produceErr
	default:
		return payload, nil
	}
}

package worker

// DefaultObjectWorkers is how many batches of chunks a seal stores at once when the Job names no number: each holds its
// chunks and their sealed copies in memory, so the workers bound the memory, and one batch at a time left the link
// mostly idle between its writes.
const DefaultObjectWorkers = 4

// objectWorkers is the Job's number of object workers, at least one.
func (j *Job) objectWorkers() int {
	if j.ObjectWorkers > 0 {
		return j.ObjectWorkers
	}
	return DefaultObjectWorkers
}

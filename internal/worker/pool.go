package worker

// DefaultObjectWorkers is how many objects of a set a seal or a materialize moves at once when the Job names no number:
// each holds one part and its sealed copy (about twice the part size) in memory, so the workers bound the memory, and
// one object at a time left a step's link mostly idle between its reads and writes.
const DefaultObjectWorkers = 4

// objectWorkers is the Job's number of object workers, at least one.
func (j *Job) objectWorkers() int {
	if j.ObjectWorkers > 0 {
		return j.ObjectWorkers
	}
	return DefaultObjectWorkers
}

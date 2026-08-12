package store

import (
	"sync"
	"time"
)

type Task struct {
	ID        string  `json:"id"`
	Status    string  `json:"status"`
	Progress  float64 `json:"progress"`
	ImageURL  string  `json:"image_url,omitempty"`
	Error     string  `json:"error,omitempty"`
	CreatedAt int64   `json:"created_at"`
	UpdatedAt int64   `json:"updated_at"`
}
type Tasks struct {
	mu    sync.RWMutex
	items map[string]Task
	max   int
}

func NewTasks(max int) *Tasks { return &Tasks{items: map[string]Task{}, max: max} }
func (t *Tasks) Put(task Task) {
	t.mu.Lock()
	defer t.mu.Unlock()
	task.UpdatedAt = time.Now().Unix()
	if task.CreatedAt == 0 {
		task.CreatedAt = task.UpdatedAt
	}
	t.items[task.ID] = task
	if len(t.items) > t.max {
		var oldest string
		var ts int64 = 1<<63 - 1
		for id, row := range t.items {
			if row.CreatedAt < ts {
				oldest = id
				ts = row.CreatedAt
			}
		}
		delete(t.items, oldest)
	}
}
func (t *Tasks) Get(id string) (Task, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	task, ok := t.items[id]
	return task, ok
}

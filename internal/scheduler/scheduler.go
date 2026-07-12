// Package scheduler picks which worker node a service should run on.
//
// Strategy: among connected workers with enough free capacity for the
// request, pick the one with the most free RAM ("spread" — favors even
// distribution over bin-packing, the safer default for a homelab/small-team
// audience where accidentally overloading a single node is worse than
// slightly underusing hardware).
//
// Concurrent deploys are protected by a short-lived in-memory reservation:
// SelectWorker holds a claim on the chosen worker's headroom for a bounded
// time so a second, concurrent deploy doesn't pick the same worker before
// the first one's container is actually running and its resource usage
// shows up in a real heartbeat.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tidefly-oss/tidefly-plane/internal/models"
	"gorm.io/gorm"
)

var ErrNoCapacity = errors.New("no connected worker has enough free capacity")

// reservationTTL bounds how long a claim holds a worker's headroom before
// it's assumed stale and released. Must comfortably cover the time between
// SelectWorker and the deploy's container actually starting (image pull +
// create + start), but expire quickly enough that a crashed/aborted deploy
// doesn't permanently squat on capacity.
const reservationTTL = 2 * time.Minute

// ResourceRequest describes what a deploy needs. Zero values mean
// "no hard requirement" — a service with no configured limits can land
// on any connected worker regardless of free headroom.
type ResourceRequest struct {
	CPUCores float64
	MemMB    float64
}

type reservation struct {
	cpuCores  float64
	memMB     float64
	expiresAt time.Time
}

type Scheduler struct {
	db *gorm.DB

	mu           sync.Mutex
	reservations map[string][]reservation // workerID → active claims
}

func New(db *gorm.DB) *Scheduler {
	return &Scheduler{
		db:           db,
		reservations: make(map[string][]reservation),
	}
}

// SelectWorker returns the worker ID best suited to run a service with the
// given resource request, and reserves that headroom against the worker so
// concurrent calls don't overcommit it. The reservation is released
// automatically after reservationTTL, or explicitly via Release once the
// deploy is confirmed running (heartbeat will reflect the real usage by
// then, making the manual release a cleanup optimization, not a
// correctness requirement).
func (s *Scheduler) SelectWorker(ctx context.Context, req ResourceRequest) (string, error) {
	var workers []models.WorkerNode
	if err := s.db.WithContext(ctx).
		Where("status = ?", models.WorkerStatusConnected).
		Find(&workers).Error; err != nil {
		return "", fmt.Errorf("scheduler: list workers: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked()

	var best *models.WorkerNode
	var bestFreeMem float64

	for i := range workers {
		w := &workers[i]
		reservedCPU, reservedMem := s.reservedLocked(w.ID)

		hasCapacityInfo := w.CPUCores > 0 && w.MemTotalMB > 0
		if !hasCapacityInfo {
			if req.CPUCores > 0 || req.MemMB > 0 {
				continue // can't judge fit without reported capacity
			}
		} else {
			freeCPU := w.FreeCPUCores() - reservedCPU
			freeMem := w.FreeMemMB() - reservedMem
			if req.CPUCores > 0 && freeCPU < req.CPUCores {
				continue
			}
			if req.MemMB > 0 && freeMem < req.MemMB {
				continue
			}
		}

		freeMem := w.FreeMemMB() - reservedMem
		if best == nil || freeMem > bestFreeMem {
			best = w
			bestFreeMem = freeMem
		}
	}

	if best == nil {
		return "", ErrNoCapacity
	}

	s.reservations[best.ID] = append(s.reservations[best.ID], reservation{
		cpuCores:  req.CPUCores,
		memMB:     req.MemMB,
		expiresAt: time.Now().Add(reservationTTL),
	})

	return best.ID, nil
}

// Release drops the most recently made reservation for a worker early —
// call this once a deploy to that worker is confirmed (container running)
// so subsequent scheduling decisions see accurate headroom sooner instead
// of waiting out the full TTL. Safe to call even if nothing is reserved.
func (s *Scheduler) Release(workerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	claims := s.reservations[workerID]
	if len(claims) == 0 {
		return
	}
	s.reservations[workerID] = claims[:len(claims)-1]
}

// reservedLocked sums non-expired reservations for a worker. Caller must
// hold s.mu.
func (s *Scheduler) reservedLocked(workerID string) (cpuCores, memMB float64) {
	now := time.Now()
	for _, r := range s.reservations[workerID] {
		if r.expiresAt.Before(now) {
			continue
		}
		cpuCores += r.cpuCores
		memMB += r.memMB
	}
	return
}

// evictExpiredLocked prunes stale reservations so the map doesn't grow
// unbounded. Caller must hold s.mu.
func (s *Scheduler) evictExpiredLocked() {
	now := time.Now()
	for workerID, claims := range s.reservations {
		live := claims[:0]
		for _, r := range claims {
			if r.expiresAt.After(now) {
				live = append(live, r)
			}
		}
		if len(live) == 0 {
			delete(s.reservations, workerID)
		} else {
			s.reservations[workerID] = live
		}
	}
}

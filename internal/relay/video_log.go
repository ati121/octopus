package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/utils/safe"
	"github.com/tidwall/gjson"
)

// Like the relay logs, tracking is process-local. Only a live job needs its raw
// ID for a fallback GET. Never retain the HTTP request, response or credentials.
const (
	videoPollDelay  = 15 * time.Second
	videoTrackLimit = 2 * time.Hour
	maxVideoLogs    = 512
)

type videoLogKey struct {
	binding uint64
	owner   int
	id      string
}

type videoLog struct {
	entry      model.RelayLog
	created    int64
	expires    int64
	nextPoll   time.Time
	retryUntil time.Time // Provider floor, independent of due's transient reservation.
}

type videoLogTracker struct {
	mu   sync.Mutex
	jobs map[videoLogKey]*videoLog
}

var videoLogs = videoLogTracker{jobs: make(map[videoLogKey]*videoLog)}

// Optional upstream fields must never cause an accepted POST to be rejected.
// Only normalized, allowlisted statuses are exposed to log subscribers.
type videoObservation struct {
	status             string
	progress           int
	created, completed int64
	expires            int64
}

func observeVideo(data []byte) videoObservation {
	fields := gjson.GetManyBytes(data, "status", "progress", "created_at", "completed_at", "expires_at")
	o := videoObservation{created: fields[2].Int(), completed: fields[3].Int(), expires: fields[4].Int()}
	switch strings.ToLower(strings.TrimSpace(fields[0].String())) {
	case "queued", "pending":
		o.status = "queued"
	case "in_progress", "running", "processing":
		o.status = "in_progress"
	case "completed", "succeeded":
		o.status = "completed"
	case "failed", "error":
		o.status = "failed"
	case "canceled", "cancelled":
		o.status = "canceled"
	case "expired":
		o.status = "expired"
	}
	if p := fields[1].Int(); p > 0 && p <= 100 {
		o.progress = int(p)
	}
	return o
}

func (t *videoLogTracker) start(s *videoSubmission, entry model.RelayLog) {
	key := videoLogKey{s.task.ID, s.task.APIKeyID, s.id}
	now := time.Now()
	entry.Video = &model.RelayLogVideo{SubmissionMs: entry.UseTime}
	entry.Success, entry.UseTime, entry.StartTimeMs = false, 0, now.UnixMilli()
	job := &videoLog{entry: entry}
	o := observeVideo(s.data)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.jobs[key] = job
	t.updateLocked(key, job, o, now, s.response.Header.Get("Retry-After"))
}

func (t *videoLogTracker) observe(task *model.VideoTask, id string, o videoObservation, retryAfter string) {
	key := videoLogKey{task.ID, task.APIKeyID, id}
	t.mu.Lock()
	defer t.mu.Unlock()
	if job := t.jobs[key]; job != nil {
		t.updateLocked(key, job, o, time.Now(), retryAfter)
	}
}

func nextVideoPoll(now time.Time, retryAfter string) time.Time {
	if retryAfter != "" {
		if seconds, err := strconv.ParseUint(retryAfter, 10, 32); err == nil {
			return now.Add(max(videoPollDelay, time.Duration(seconds)*time.Second))
		}
		if at, err := http.ParseTime(retryAfter); err == nil && at.After(now.Add(videoPollDelay)) {
			return at
		}
	}
	return now.Add(videoPollDelay)
}

// Prefer the provider's timestamps (Unix seconds, or milliseconds for some
// compatible APIs). Missing, inverted or implausible pairs use the local clock.
func videoDuration(created, completed, elapsed int64) (ms int, estimated bool) {
	if created > 0 && completed > created {
		delta := completed - created
		if created < 1e12 && delta <= 86400 {
			return int(delta * 1000), false
		}
		if created >= 1e12 && delta <= 86400000 {
			return int(delta), false
		}
	}
	return int(max(0, elapsed)), true
}

// Serialize updates through publication so a late poll cannot resurrect a
// finished log. Network and database calls always happen outside this lock.
func (t *videoLogTracker) updateLocked(key videoLogKey, job *videoLog, o videoObservation, now time.Time, retryAfter string) {
	if o.created > 0 {
		job.created = o.created
	}
	if o.expires > 0 {
		job.expires = o.expires
	}
	entry := job.entry
	v := *entry.Video // previous snapshots can still be queued for SSE
	if o.status == "" || o.status == "queued" || o.status == "in_progress" {
		switch {
		case job.expires > 0 && job.expires <= now.Unix():
			o.status = "expired"
		case len(t.jobs) > maxVideoLogs:
			o.status = "unconfirmed"
		default:
			job.nextPoll = nextVideoPoll(now, retryAfter)
			if job.nextPoll.Before(job.retryUntil) {
				job.nextPoll = job.retryUntil
			} else if retryAfter != "" {
				job.retryUntil = job.nextPoll
			}
			if o.status != "" && v.Status != "in_progress" {
				v.Status = o.status
			}
			if v.Status == "" {
				v.Status = "pending"
			}
			v.Progress = max(v.Progress, o.progress)
			if *entry.Video != v {
				entry.Video = &v
				job.entry = entry
				op.RelayLogProgress(entry)
			}
			return
		}
	}
	delete(t.jobs, key)
	switch o.status {
	case "completed":
		entry.Success = true
		v.Progress = 100
	case "failed":
		entry.Error = "视频生成失败"
	case "canceled":
		entry.Error = "视频任务已取消"
	case "deleted":
		entry.Error = "视频任务已删除"
	case "expired":
		entry.Error = "视频任务已过期"
	default:
		o.status = "unconfirmed"
		entry.Error = "视频追踪已停止，生成结果未确认"
	}
	elapsed := now.UnixMilli() - entry.StartTimeMs
	if v.Status == "" { // The POST itself returned a terminal result.
		elapsed = int64(v.SubmissionMs)
	}
	v.Status = o.status
	entry.UseTime, v.Estimated = videoDuration(job.created, o.completed, elapsed)
	entry.Video = &v
	summary, _ := json.Marshal(v)
	entry.ResponseContent = string(summary)
	_ = op.RelayLogUpdate(context.Background(), entry)
}

// PollPendingVideos only takes over after client status requests go quiet.
// The task scheduler prevents overlapping runs. Limit simultaneous upstream GETs.
func PollPendingVideos() {
	var wg sync.WaitGroup
	for _, key := range videoLogs.due(time.Now()) {
		wg.Add(1)
		safe.Go("video-status", func() {
			defer wg.Done()
			videoLogs.poll(key)
		})
	}
	wg.Wait()
}

func (t *videoLogTracker) due(now time.Time) []videoLogKey {
	t.mu.Lock()
	defer t.mu.Unlock()
	var keys []videoLogKey
	for key, job := range t.jobs {
		switch {
		case job.expires > 0 && job.expires <= now.Unix():
			t.updateLocked(key, job, videoObservation{status: "expired"}, now, "")
		case now.Sub(time.UnixMilli(job.entry.StartTimeMs)) >= videoTrackLimit:
			t.updateLocked(key, job, videoObservation{status: "unconfirmed"}, now, "")
		case len(keys) < 8 && !now.Before(job.nextPoll):
			job.nextPoll = now.Add(time.Minute) // back off on transient failures
			keys = append(keys, key)
		}
	}
	return keys
}

func (t *videoLogTracker) poll(key videoLogKey) {
	ctx, cancel := context.WithTimeout(context.Background(), min(10*time.Second, time.Duration(relayRequestTimeoutSeconds())*time.Second))
	defer cancel()
	owner, err := op.APIKeyGet(key.owner, ctx)
	if err != nil || !owner.Enabled || owner.ExpireAt > 0 && owner.ExpireAt < time.Now().Unix() {
		return
	}
	task, err := op.VideoTaskGet(ctx, key.owner, key.id)
	if err != nil || task == nil || task.ID != key.binding || !owner.ModelAllowed(task.RequestModel) {
		return
	}
	route := originalVideoRoute(ctx, task)
	if route == nil {
		return
	}
	wire, err := route.taskRequest(ctx, &http.Request{Method: http.MethodGet}, key.id, false)
	if err != nil {
		return
	}
	res, err := route.send(ctx, wire)
	if err != nil {
		return
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if retry := res.Header.Get("Retry-After"); retry != "" {
			t.observe(task, key.id, videoObservation{}, retry)
		}
		return
	}
	data, err := readVideoMetadata(res)
	var job videoMetadata
	if err != nil || json.Unmarshal(data, &job) != nil || job.ID != key.id {
		return
	}
	if job.ExpiresAt > 0 && job.ExpiresAt != task.ExpiresAt {
		_ = op.VideoTaskSetExpiry(ctx, task.ID, job.ExpiresAt)
	}
	t.observe(task, key.id, observeVideo(data), res.Header.Get("Retry-After"))
}

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type jobStatus string

const (
	statusQueued   jobStatus = "queued"
	statusRunning  jobStatus = "running"
	statusFinished jobStatus = "finished"
	statusFailed   jobStatus = "failed"
	statusCanceled jobStatus = "canceled"
)

const (
	maxJobsInMemory  = 500
	maxLogLines      = 80
	maxLogLineLen    = 400
	watchInterval    = 5 * time.Second
	ramWatchInterval = time.Second
)

// ramSlack is added to every RAM reservation, on top of the saved video
// information, for subtitles, thumbnails and estimation error. It is also
// the step by which a growing job's reservation is raised. A variable so
// tests can shrink it.
var ramSlack int64 = 8 << 20

var (
	jobIDRe       = regexp.MustCompile(`^[0-9a-f]{32}$`)
	jobDirRe      = regexp.MustCompile(`^job-[0-9a-f]{32}$`)
	formatPartRe  = regexp.MustCompile(`\.f[0-9A-Za-z_-]+$`)
	noSpaceRe     = regexp.MustCompile(`(?i)no space left on device|not enough space on the disk|errno 28\b`)
	errCanceled   = errors.New("canceled")
	errRAMFull    = errors.New("the download did not fit into the RAM cache")
	errJobMissing = &userError{404, M("download not found")}
)

// stageDownloading is the stage in which the dashboard shows progress details.
var stageDownloading = N("Downloading")

// Job is one download. All fields are protected by Manager.mu.
type Job struct {
	ID    string
	Owner string
	Spec  *JobSpec
	Title string

	Status     jobStatus
	Stage      string // English; translated when shown
	Part       int
	Parts      int
	Percent    float64 // -1 = unknown
	Downloaded int64
	Total      int64
	Speed      float64
	ETA        int // seconds, -1 = unknown
	FileName   string
	FileSize   int64
	Error      Msg
	Created    time.Time
	Started    time.Time
	Ended      time.Time

	// Storage. The finished file lives in home (a job folder in download_dir
	// or ram_dir). work, if set, is where yt-dlp keeps partial files and does
	// all merging and converting; only the finished file is moved to home.
	home        string
	work        string
	inRAM       bool  // home is in ram_dir
	ramRun      bool  // the current run uses ram_dir (as home or as work)
	ramHeld     int64 // bytes of the RAM budget held by this job
	ramOverflow bool  // the run outgrew the RAM budget
	fetched     bool  // the owner has downloaded the finished file completely

	logLines     []string
	lastError    string // yt-dlp's last ERROR line
	skipReason   Msg
	cancel       context.CancelFunc
	userCanceled bool
	removed      bool
	killReason   Msg
}

func (j *Job) active() bool { return j.Status == statusQueued || j.Status == statusRunning }

// dirs lists the job's folders.
func (j *Job) dirs() []string {
	if j.work != "" && j.work != j.home {
		return []string{j.home, j.work}
	}
	return []string{j.home}
}

func (j *Job) addLogLocked(line string) {
	if len(j.logLines) >= maxLogLines {
		copy(j.logLines, j.logLines[1:])
		j.logLines = j.logLines[:maxLogLines-1]
	}
	j.logLines = append(j.logLines, truncateRunes(line, maxLogLineLen))
}

// JobView is what the dashboard receives. Texts are in the visitor's language.
type JobView struct {
	ID          string    `json:"id"`
	URL         string    `json:"url"`
	Title       string    `json:"title"`
	Summary     string    `json:"summary"`
	Status      jobStatus `json:"status"`
	Stage       string    `json:"stage,omitempty"`
	Downloading bool      `json:"downloading,omitempty"` // the stage with progress details
	Part        int       `json:"part,omitempty"`
	Parts       int       `json:"parts,omitempty"`
	Percent     float64   `json:"percent"`
	Downloaded  int64     `json:"downloaded,omitempty"`
	Total       int64     `json:"total,omitempty"`
	Speed       float64   `json:"speed,omitempty"`
	ETA         int       `json:"eta"`
	QueuePos    int       `json:"queue_pos,omitempty"`
	FileName    string    `json:"file_name,omitempty"`
	FileSize    int64     `json:"file_size,omitempty"`
	Error       string    `json:"error,omitempty"`
	Created     int64     `json:"created"`
	ExpiresIn   int64     `json:"expires_in,omitempty"`
}

type JobList struct {
	Jobs    []JobView `json:"jobs"`
	Running int       `json:"running"`
	Queued  int       `json:"queued"`
	Slots   int       `json:"slots"`
	RAMUsed int64     `json:"ram_used,omitempty"`
	RAMMax  int64     `json:"ram_max,omitempty"`
}

// Manager owns the queue and runs at most MaxConcurrentDownloads yt-dlp
// processes at a time. Jobs live in memory only; their files are removed
// after file_retention (and on restart).
type Manager struct {
	cfg     *Config
	mu      sync.Mutex
	cond    *sync.Cond
	jobs    map[string]*Job
	queue   []*Job
	closed  bool
	ramUsed int64 // RAM budget in use: reservations of running jobs + files kept in RAM
	wg      sync.WaitGroup
}

func newManager(cfg *Config) *Manager {
	m := &Manager{cfg: cfg, jobs: map[string]*Job{}}
	m.cond = sync.NewCond(&m.mu)
	return m
}

func (m *Manager) start() {
	for i := 0; i < m.cfg.MaxConcurrentDownloads; i++ {
		m.wg.Add(1)
		go m.worker()
	}
}

func newJobID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func (m *Manager) diskHome(j *Job) string { return filepath.Join(m.cfg.downloadDir, "job-"+j.ID) }

func (m *Manager) diskWork(j *Job) string {
	if m.cfg.tempDir == "" {
		return ""
	}
	return filepath.Join(m.cfg.tempDir, "job-"+j.ID)
}

func (m *Manager) setRAMHeldLocked(j *Job, n int64) {
	m.ramUsed += n - j.ramHeld
	j.ramHeld = n
}

func (m *Manager) submit(owner string, spec *JobSpec) (*Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, &userError{503, M("the server is shutting down")}
	}
	active := 0
	for _, j := range m.jobs {
		if j.Owner == owner && j.active() {
			active++
		}
	}
	if active >= m.cfg.MaxActiveJobsPerUser {
		return nil, &userError{429, M("you already have {n} {n|download|downloads} in progress; wait until one finishes", "n", active)}
	}
	if len(m.queue) >= m.cfg.MaxQueuedJobs {
		return nil, &userError{503, M("the queue is full right now, try again in a few minutes")}
	}
	if len(m.jobs) >= maxJobsInMemory && !m.evictOldestEndedLocked() {
		return nil, &userError{503, M("too many downloads on the server, try again later")}
	}
	j := &Job{
		ID: newJobID(), Owner: owner, Spec: spec, Title: spec.Title,
		Status: statusQueued, Percent: -1, ETA: -1, Created: time.Now(),
	}
	j.home, j.work = m.diskHome(j), m.diskWork(j)
	m.jobs[j.ID] = j
	m.queue = append(m.queue, j)
	m.cond.Signal()
	return j, nil
}

// evictOldestEndedLocked forgets the oldest finished/failed/canceled job.
func (m *Manager) evictOldestEndedLocked() bool {
	var victim *Job
	for _, j := range m.jobs {
		if !j.active() && (victim == nil || j.Ended.Before(victim.Ended)) {
			victim = j
		}
	}
	if victim == nil {
		return false
	}
	delete(m.jobs, victim.ID)
	m.setRAMHeldLocked(victim, 0)
	go removeDirs(victim.dirs())
	return true
}

func removeDirs(dirs []string) {
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}

func (m *Manager) worker() {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		for len(m.queue) == 0 && !m.closed {
			m.cond.Wait()
		}
		if m.closed {
			m.mu.Unlock()
			return
		}
		j := m.queue[0]
		m.queue[0] = nil
		m.queue = m.queue[1:]
		var ctx context.Context
		var cancel context.CancelFunc
		if m.cfg.downloadTimeout > 0 {
			ctx, cancel = context.WithTimeout(context.Background(), m.cfg.downloadTimeout)
		} else {
			ctx, cancel = context.WithCancel(context.Background())
		}
		j.cancel = cancel
		j.Status = statusRunning
		j.Started = time.Now()
		j.Stage = N("Starting")
		m.mu.Unlock()

		name, size, err := m.download(ctx, j)
		cancel()
		m.finish(j, name, size, err)
	}
}

func (m *Manager) download(ctx context.Context, j *Job) (string, int64, error) {
	var info []byte
	if m.cfg.ramDir != "" {
		// Ask yt-dlp first which formats it will fetch and how big they are,
		// then decide between RAM and disk. The actual download reuses that
		// answer (--load-info-json), so YouTube is only asked once.
		var sel *selectionInfo
		var err error
		if info, sel, err = m.fetchInfo(ctx, j); err != nil {
			return "", 0, err
		}
		m.planStorage(j, j.Spec.estimate(sel), int64(len(info)))
	}
	m.mu.Lock()
	ramOnly := j.inRAM
	m.mu.Unlock()
	if !ramOnly {
		if err := m.ensureStorage(); err != nil {
			return "", 0, err
		}
	}
	name, size, err := m.run(ctx, j, info)
	if errors.Is(err, errRAMFull) && ctx.Err() == nil {
		removeDirs(m.moveToDisk(j))
		if err := m.ensureStorage(); err != nil {
			return "", 0, err
		}
		name, size, err = m.run(ctx, j, info)
	}
	if err == nil {
		err = m.keepOrSpill(j, name, size)
	}
	return name, size, err
}

// keepOrSpill moves a finished file out of RAM when it is bigger than the
// RAM cache allows: the estimate was off and the download was too quick for
// the watchdog to notice. One copy to disk keeps the RAM budget honest.
func (m *Manager) keepOrSpill(j *Job, name string, size int64) error {
	m.mu.Lock()
	spill := j.inRAM && (size > m.cfg.ramMaxFile || m.ramUsed-j.ramHeld+size > m.cfg.ramMax)
	ramHome, diskHome := j.home, m.diskHome(j)
	m.mu.Unlock()
	if !spill {
		return nil
	}
	if err := m.ensureStorage(); err != nil {
		return err
	}
	if err := os.MkdirAll(diskHome, 0o750); err != nil {
		log.Printf("job %s: %v", j.ID[:8], err)
		return failure(M("the server could not create a download folder"))
	}
	if err := copyFile(filepath.Join(ramHome, name), filepath.Join(diskHome, name)); err != nil {
		log.Printf("job %s: moving the file out of RAM: %v", j.ID[:8], err)
		_ = os.RemoveAll(diskHome)
		return failure(M("the server could not save the file"))
	}
	m.mu.Lock()
	j.home, j.inRAM = diskHome, false
	j.addLogLocked("[yt-dlp-web] the file is bigger than the RAM cache allows, saved it to disk")
	m.mu.Unlock()
	removeDirs([]string{ramHome})
	log.Printf("job %s (%s): file bigger than expected, moved from RAM to disk", j.ID[:8], j.Owner)
	return nil
}

// fetchInfo runs "yt-dlp -J" with the job's format selection.
func (m *Manager) fetchInfo(ctx context.Context, j *Job) ([]byte, *selectionInfo, error) {
	m.mu.Lock()
	j.Stage = N("Checking the video")
	m.mu.Unlock()
	cmd := exec.CommandContext(ctx, m.cfg.YtDlpPath, j.Spec.infoArgs(m.cfg)...)
	cmd.Dir = m.cfg.downloadDir
	cmd.Env = childEnv()
	stdout := &cappedBuffer{limit: maxProbeOutput}
	stderr := newLineWriter(func(s string) { m.onLine(j, s) })
	cmd.Stdout, cmd.Stderr = stdout, stderr
	prepareCmd(cmd)
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return nil, nil, m.stopError(ctx, j)
		}
		log.Printf("job %s: starting yt-dlp: %v", j.ID[:8], err)
		return nil, nil, failure(M("the server could not start yt-dlp"))
	}
	afterStart(cmd.Process.Pid)
	waitErr := cmd.Wait()
	stderr.flush()
	if ctx.Err() != nil {
		return nil, nil, m.stopError(ctx, j)
	}
	if stdout.overflow {
		return nil, nil, failure(M("the video information is too large to process"))
	}
	if waitErr != nil {
		m.mu.Lock()
		msg := j.lastError
		m.mu.Unlock()
		if msg == "" {
			return nil, nil, failure(M("yt-dlp could not read this link"))
		}
		return nil, nil, errors.New(msg)
	}
	data := onlyEntry(stdout.buf.Bytes())
	sel, err := parseSelection(data)
	if err != nil {
		return nil, nil, err
	}
	// "-J" ignores --match-filters, so check those limits here.
	if sel.IsLive || sel.LiveStatus == "is_live" || sel.LiveStatus == "is_upcoming" ||
		(m.cfg.maxDuration > 0 && sel.Duration > m.cfg.maxDuration.Seconds()) {
		return nil, nil, failure(m.skipMessage())
	}
	m.mu.Lock()
	if j.Title == "" {
		j.Title = cleanTitle(sel.Title)
	}
	m.mu.Unlock()
	return data, sel, nil
}

// planStorage decides where the job works and where its file is kept:
//   - fits the RAM budget and is small (<= ram_max_file): everything in RAM;
//   - fits the RAM budget but is bigger: processed in RAM, saved to disk once;
//   - otherwise: on disk (partial files in temp_dir if configured).
func (m *Manager) planStorage(j *Job, est sizeEstimate, infoSize int64) {
	var evicted []*Job
	where := "on disk"
	m.mu.Lock()
	switch need := est.peak + infoSize + ramSlack; {
	case !est.known:
		where = "on disk (size unknown in advance)"
	case need > m.cfg.ramMax:
		where = "on disk (too big for the RAM cache)"
	default:
		var ok bool
		if ok, evicted = m.reserveRAMLocked(j, need); !ok {
			where = "on disk (the RAM cache is busy)"
			break
		}
		j.ramRun = true
		ramPath := filepath.Join(m.cfg.ramDir, "job-"+j.ID)
		if est.final <= m.cfg.ramMaxFile {
			j.home, j.work, j.inRAM = ramPath, "", true
			where = "in RAM"
		} else {
			j.work = ramPath
			where = "in RAM, then saved to disk"
		}
	}
	size := "unknown size"
	if est.known {
		size = "about " + humanBytes(est.final)
	}
	j.addLogLocked(fmt.Sprintf("[yt-dlp-web] %s, working %s", size, where))
	m.mu.Unlock()

	for _, v := range evicted {
		log.Printf("job %s (%s): already downloaded, removed from RAM to make room", v.ID[:8], v.Owner)
		removeDirs(v.dirs())
	}
	log.Printf("job %s (%s): %s, working %s", j.ID[:8], j.Owner, size, where)
}

// reserveRAMLocked reserves n bytes of the RAM budget for j. If the budget is
// short, finished files that their owners have already downloaded are
// dropped from RAM (oldest first), but only when that frees enough.
func (m *Manager) reserveRAMLocked(j *Job, n int64) (bool, []*Job) {
	if m.ramUsed+n <= m.cfg.ramMax {
		m.setRAMHeldLocked(j, j.ramHeld+n)
		return true, nil
	}
	var candidates []*Job
	var freeable int64
	for _, o := range m.jobs {
		if o.Status == statusFinished && o.inRAM && o.fetched && !o.removed {
			candidates = append(candidates, o)
			freeable += o.ramHeld
		}
	}
	if m.ramUsed-freeable+n > m.cfg.ramMax {
		return false, nil
	}
	sort.Slice(candidates, func(a, b int) bool { return candidates[a].Ended.Before(candidates[b].Ended) })
	var evicted []*Job
	for _, o := range candidates {
		if m.ramUsed+n <= m.cfg.ramMax {
			break
		}
		delete(m.jobs, o.ID)
		m.setRAMHeldLocked(o, 0)
		evicted = append(evicted, o)
	}
	m.setRAMHeldLocked(j, j.ramHeld+n)
	return true, evicted
}

// moveToDisk switches a job whose RAM run failed for lack of space over to
// disk. It returns the RAM folders to delete.
func (m *Manager) moveToDisk(j *Job) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var stale []string
	if j.inRAM {
		stale = append(stale, j.home)
	} else if j.work != "" {
		stale = append(stale, j.work)
	}
	m.setRAMHeldLocked(j, 0)
	j.home, j.work = m.diskHome(j), m.diskWork(j)
	j.inRAM, j.ramRun, j.ramOverflow = false, false, false
	j.lastError, j.skipReason = "", Msg{}
	j.Part, j.Percent, j.Downloaded, j.Total, j.Speed, j.ETA = 0, -1, 0, 0, 0, -1
	j.Stage = N("Continuing on disk")
	j.addLogLocked("[yt-dlp-web] the download outgrew the RAM cache, starting again on disk")
	log.Printf("job %s (%s): outgrew the RAM cache, retrying on disk", j.ID[:8], j.Owner)
	return stale
}

// run executes one yt-dlp download with the job's current folders.
func (m *Manager) run(ctx context.Context, j *Job, info []byte) (string, int64, error) {
	m.mu.Lock()
	home, work, ramRun := j.home, j.work, j.ramRun
	m.mu.Unlock()
	for _, d := range []string{home, work} {
		if d == "" {
			continue
		}
		if err := os.MkdirAll(d, 0o750); err != nil {
			log.Printf("job %s: %v", j.ID[:8], err)
			return "", 0, failure(M("the server could not create a download folder"))
		}
	}
	cwd := home
	if work != "" {
		cwd = work
	}
	infoFile := ""
	if info != nil {
		infoFile = filepath.Join(cwd, ".info.json")
		if err := os.WriteFile(infoFile, info, 0o600); err != nil {
			if ramRun && noSpaceRe.MatchString(err.Error()) {
				return "", 0, errRAMFull
			}
			log.Printf("job %s: %v", j.ID[:8], err)
			return "", 0, failure(M("the server could not save the video information"))
		}
		defer os.Remove(infoFile)
	}

	runCtx, kill := context.WithCancel(ctx)
	defer kill()
	cmd := exec.CommandContext(runCtx, m.cfg.YtDlpPath, j.Spec.args(m.cfg, home, work, infoFile)...)
	cmd.Dir = cwd
	cmd.Env = childEnv()
	stdout := newLineWriter(func(s string) { m.onLine(j, s) })
	stderr := newLineWriter(func(s string) { m.onLine(j, s) })
	cmd.Stdout, cmd.Stderr = stdout, stderr
	prepareCmd(cmd) // own process group, so cancel kills yt-dlp + ffmpeg + deno
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Start(); err != nil {
		if runCtx.Err() != nil {
			return "", 0, m.stopError(ctx, j)
		}
		log.Printf("job %s: starting yt-dlp: %v", j.ID[:8], err)
		return "", 0, failure(M("the server could not start yt-dlp"))
	}
	afterStart(cmd.Process.Pid)

	watchCtx, stopWatch := context.WithCancel(runCtx)
	go m.watch(watchCtx, j, kill)
	waitErr := cmd.Wait()
	stopWatch()
	stdout.flush()
	stderr.flush()

	if runCtx.Err() != nil {
		return "", 0, m.stopError(ctx, j)
	}
	m.mu.Lock()
	lastError, skipReason := j.lastError, j.skipReason
	m.mu.Unlock()
	if waitErr != nil {
		switch {
		case ramRun && noSpaceRe.MatchString(lastError):
			return "", 0, errRAMFull
		case lastError != "":
			return "", 0, errors.New(lastError)
		case !skipReason.isZero():
			return "", 0, failure(skipReason)
		}
		return "", 0, failure(M("yt-dlp failed ({problem})", "problem", waitErr.Error()))
	}
	name, fileSize := findOutputFile(home)
	switch {
	case name == "" && !skipReason.isZero():
		return "", 0, failure(skipReason)
	case name == "":
		return "", 0, failure(M("yt-dlp finished but produced no file"))
	case fileSize == 0:
		return "", 0, failure(M("yt-dlp produced an empty file"))
	}
	return name, fileSize, nil
}

// stopError explains why a run was stopped before yt-dlp finished.
func (m *Manager) stopError(ctx context.Context, j *Job) error {
	m.mu.Lock()
	userCanceled, ramOverflow, killReason := j.userCanceled, j.ramOverflow, j.killReason
	m.mu.Unlock()
	switch {
	case userCanceled:
		return errCanceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return failure(M("stopped after {time} (the server's time limit)", "time", span(m.cfg.downloadTimeout)))
	case ramOverflow:
		return errRAMFull
	case !killReason.isZero():
		return failure(killReason)
	}
	return failure(M("stopped"))
}

func (m *Manager) finish(j *Job, name string, size int64, err error) {
	// Delete what is not kept before reporting the outcome, so that the RAM
	// reserved for the job is released only once its files are really gone.
	m.mu.Lock()
	var gone []string
	if err == nil && !j.removed {
		if j.work != "" && j.work != j.home {
			gone = []string{j.work}
		}
	} else {
		gone = j.dirs()
	}
	m.mu.Unlock()
	removeDirs(gone)

	m.mu.Lock()
	j.Ended = time.Now()
	j.cancel = nil
	j.Stage = ""
	j.Speed = 0
	j.ETA = -1
	switch {
	case errors.Is(err, errCanceled):
		j.Status = statusCanceled
	case err != nil:
		j.Status = statusFailed
		j.Error = msgOf(err)
	default:
		j.Status = statusFinished
		j.Percent = 100
		j.FileName = name
		j.FileSize = size
		if j.Title == "" {
			j.Title = strings.TrimSuffix(name, filepath.Ext(name))
		}
	}
	var stale []string
	if j.Status == statusFinished && !j.removed {
		// Keep the file; the work folder is gone, and so is its RAM reservation.
		j.work, j.ramRun = "", false
		if j.inRAM {
			m.setRAMHeldLocked(j, size)
		} else {
			m.setRAMHeldLocked(j, 0)
		}
	} else {
		stale = j.dirs() // usually removed above already; covers a delete that came in meanwhile
		m.setRAMHeldLocked(j, 0)
		if j.removed {
			delete(m.jobs, j.ID)
		}
	}
	status, owner, msg, inRAM := j.Status, j.Owner, j.Error, j.inRAM
	m.mu.Unlock()

	removeDirs(stale)
	short := j.ID[:8]
	switch status {
	case statusFinished:
		where := ""
		if inRAM {
			where = " (in RAM)"
		}
		log.Printf("job %s (%s): finished, %s%s", short, owner, humanBytes(size), where)
	case statusFailed:
		log.Printf("job %s (%s): failed: %s", short, owner, msg)
	case statusCanceled:
		log.Printf("job %s (%s): canceled", short, owner)
	}
}

// watch guards a running download. RAM runs are checked every second: if a
// job outgrows its reservation and the budget has no room left, the run is
// stopped and restarted on disk. Disk runs are stopped when free space drops
// below min_free_space or the job grows far beyond max_file_size (streams of
// unknown size are not covered by yt-dlp's own --max-filesize check).
func (m *Manager) watch(ctx context.Context, j *Job, kill context.CancelFunc) {
	m.mu.Lock()
	ramFolder := ""
	var diskFolders []string
	switch {
	case j.inRAM:
		ramFolder = j.home
	case j.ramRun:
		ramFolder, diskFolders = j.work, []string{j.home}
	default:
		diskFolders = j.dirs()
	}
	m.mu.Unlock()
	interval := watchInterval
	if ramFolder != "" {
		interval = ramWatchInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var total int64
		if ramFolder != "" {
			used := dirSize(ramFolder)
			total += used
			m.mu.Lock()
			if used > j.ramHeld {
				grow := used - j.ramHeld + ramSlack
				if m.ramUsed+grow <= m.cfg.ramMax {
					m.setRAMHeldLocked(j, j.ramHeld+grow)
				} else {
					j.ramOverflow = true
				}
			}
			overflow := j.ramOverflow
			m.mu.Unlock()
			if overflow {
				kill()
				return
			}
		}
		var reason Msg
		if m.cfg.minFreeSpace > 0 {
			for _, d := range diskFolders {
				if free, err := diskFree(d); err == nil && free < m.cfg.minFreeSpace {
					reason = M("stopped: the server is running out of disk space")
					break
				}
			}
		}
		if reason.isZero() && m.cfg.maxFileSize > 0 {
			for _, d := range diskFolders {
				total += dirSize(d)
			}
			if total > 3*m.cfg.maxFileSize {
				reason = M("stopped: the download grew beyond the server's limit ({size})", "size", size(m.cfg.maxFileSize))
			}
		}
		if !reason.isZero() {
			m.mu.Lock()
			j.killReason = reason
			m.mu.Unlock()
			kill()
			return
		}
	}
}

// ensureStorage makes room on disk before a download starts: when the quota
// is used up or free disk space is low, the oldest finished files on disk are
// deleted first.
func (m *Manager) ensureStorage() error {
	for i := 0; i < maxJobsInMemory; i++ {
		full := false
		if m.cfg.maxStorage > 0 {
			used := dirSize(m.cfg.downloadDir)
			if m.cfg.tempDir != "" {
				used += dirSize(m.cfg.tempDir)
			}
			full = used >= m.cfg.maxStorage
		}
		for _, d := range []string{m.cfg.downloadDir, m.cfg.tempDir} {
			if full || d == "" || m.cfg.minFreeSpace <= 0 {
				continue
			}
			if free, err := diskFree(d); err == nil && free <= m.cfg.minFreeSpace {
				full = true
			}
		}
		if !full {
			return nil
		}
		if !m.evictOldestFinishedOnDisk() {
			break
		}
	}
	return failure(M("the server is out of storage space right now; try again later"))
}

func (m *Manager) evictOldestFinishedOnDisk() bool {
	m.mu.Lock()
	var victim *Job
	for _, j := range m.jobs {
		if j.Status == statusFinished && !j.inRAM && !j.removed && (victim == nil || j.Ended.Before(victim.Ended)) {
			victim = j
		}
	}
	if victim != nil {
		delete(m.jobs, victim.ID)
	}
	m.mu.Unlock()
	if victim == nil {
		return false
	}
	log.Printf("job %s (%s): file deleted early to free storage", victim.ID[:8], victim.Owner)
	removeDirs(victim.dirs())
	return true
}

var ppLabels = map[string]string{
	"Merger":              N("Merging video and audio"),
	"ExtractAudio":        N("Converting audio"),
	"VideoRemuxer":        N("Remuxing"),
	"VideoConvertor":      N("Converting video"),
	"Metadata":            N("Writing metadata"),
	"EmbedSubtitle":       N("Embedding subtitles"),
	"SubtitlesConvertor":  N("Converting subtitles"),
	"EmbedThumbnail":      N("Embedding thumbnail"),
	"ThumbnailsConvertor": N("Converting thumbnail"),
	"SponsorBlock":        N("Fetching SponsorBlock segments"),
	"ModifyChapters":      N("Cutting out segments"),
	"MoveFiles":           N("Finishing"),
}

func (m *Manager) skipMessage() Msg {
	if m.cfg.maxDuration > 0 {
		return M("skipped: live streams and videos longer than {time} can't be downloaded here", "time", span(m.cfg.maxDuration))
	}
	return M("skipped: live streams can't be downloaded here")
}

func (m *Manager) onLine(j *Job, line string) {
	line = strings.TrimSpace(stripANSI(line))
	if line == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if rest, ok := strings.CutPrefix(line, "@@P "); ok {
		j.applyProgress(rest)
		return
	}
	if rest, ok := strings.CutPrefix(line, "@@PP "); ok {
		status, name, _ := strings.Cut(rest, "|")
		if status == "started" {
			label, ok := ppLabels[name]
			switch {
			case ok:
			case strings.HasPrefix(name, "Fixup"):
				label = N("Fixing up the file")
			default:
				label = N("Processing")
			}
			j.Stage = label
			j.Percent, j.Speed, j.ETA = -1, 0, -1
		}
		return
	}

	// Show paths relative to the job folders; users don't need server paths.
	for _, d := range []string{j.work, j.home} {
		if d != "" {
			line = strings.ReplaceAll(line, d+string(filepath.Separator), "")
			line = strings.ReplaceAll(line, d, "")
		}
	}

	switch {
	case strings.HasPrefix(line, "[download] Destination:"):
		name := strings.TrimSpace(strings.TrimPrefix(line, "[download] Destination:"))
		ext := filepath.Ext(name)
		if ignoredOutputExts[strings.ToLower(ext)] {
			break // subtitles and thumbnails are not media parts
		}
		j.Part++
		j.Stage = stageDownloading
		j.Percent, j.Downloaded, j.Total, j.Speed, j.ETA = -1, 0, 0, 0, -1
		if j.Title == "" {
			base := strings.TrimSuffix(filepath.Base(name), ext)
			j.Title = cleanTitle(formatPartRe.ReplaceAllString(base, ""))
		}
	case strings.HasPrefix(line, "[info] ") && strings.Contains(line, "format(s): "):
		_, list, _ := strings.Cut(line, "format(s): ")
		j.Parts = strings.Count(strings.TrimSpace(list), "+") + 1
	case strings.HasPrefix(line, "ERROR:"):
		j.lastError = cleanErrorMessage(line)
	case strings.Contains(line, "does not pass filter"):
		j.skipReason = m.skipMessage()
	case strings.Contains(line, "larger than max-filesize"):
		j.skipReason = M("the file is larger than this server allows ({size}); pick a lower quality", "size", size(m.cfg.maxFileSize))
	}
	j.addLogLocked(line)
}

// applyProgress parses "status|downloaded|total|estimate|speed|eta|frag|frags"
// (see progressTemplate). yt-dlp prints NA for unknown values.
func (j *Job) applyProgress(s string) {
	f := strings.Split(s, "|")
	if len(f) < 8 {
		return
	}
	num := func(i int) float64 {
		v, err := strconv.ParseFloat(strings.TrimSpace(f[i]), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return -1
		}
		return v
	}
	done, total, estimate, speed, eta, frag, frags := num(1), num(2), num(3), num(4), num(5), num(6), num(7)
	if total <= 0 {
		total = estimate
	}
	if j.Part == 0 {
		j.Part = 1
	}
	j.Stage = stageDownloading
	pct := -1.0
	switch {
	case f[0] == "finished":
		pct = 100
	case total > 0 && done >= 0:
		pct = math.Min(100, done/total*100)
	case frags > 0 && frag >= 0:
		pct = math.Min(100, frag/frags*100)
	}
	j.Percent = pct
	if done >= 0 {
		j.Downloaded = int64(done)
	}
	if total > 0 {
		j.Total = int64(total)
	}
	j.Speed = math.Max(speed, 0)
	j.ETA = -1
	if eta >= 0 {
		j.ETA = int(eta)
	}
}

func (m *Manager) cancel(owner, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil || j.Owner != owner {
		return errJobMissing
	}
	m.stopLocked(j)
	return nil
}

// stopLocked cancels a queued or running job.
func (m *Manager) stopLocked(j *Job) {
	switch j.Status {
	case statusQueued:
		for i, q := range m.queue {
			if q == j {
				m.queue = append(m.queue[:i], m.queue[i+1:]...)
				break
			}
		}
		j.Status = statusCanceled
		j.Ended = time.Now()
	case statusRunning:
		j.userCanceled = true
		j.Stage = N("Canceling")
		if j.cancel != nil {
			j.cancel()
		}
	}
}

func (m *Manager) remove(owner, id string) error {
	m.mu.Lock()
	j := m.jobs[id]
	if j == nil || j.Owner != owner {
		m.mu.Unlock()
		return errJobMissing
	}
	if j.Status == statusRunning {
		// The worker deletes it once yt-dlp has exited.
		j.removed = true
		m.stopLocked(j)
		m.mu.Unlock()
		return nil
	}
	m.stopLocked(j)
	delete(m.jobs, id)
	m.setRAMHeldLocked(j, 0)
	dirs := j.dirs()
	m.mu.Unlock()
	removeDirs(dirs)
	return nil
}

// markFetched records that the owner has downloaded the whole file, which
// makes a file kept in RAM eligible to be dropped when RAM is needed.
func (m *Manager) markFetched(owner, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.jobs[id]; j != nil && j.Owner == owner && j.Status == statusFinished {
		j.fetched = true
	}
}

// list describes the owner's jobs, with texts in lang.
func (m *Manager) list(owner, lang string) JobList {
	m.mu.Lock()
	defer m.mu.Unlock()
	pos := make(map[*Job]int, len(m.queue))
	for i, q := range m.queue {
		pos[q] = i + 1
	}
	out := JobList{Jobs: []JobView{}, Queued: len(m.queue), Slots: m.cfg.MaxConcurrentDownloads}
	if m.cfg.ramDir != "" {
		out.RAMUsed, out.RAMMax = m.ramUsed, m.cfg.ramMax
	}
	now := time.Now()
	for _, j := range m.jobs {
		if j.Status == statusRunning {
			out.Running++
		}
		if j.Owner != owner || j.removed {
			continue
		}
		v := JobView{
			ID: j.ID, URL: j.Spec.URL, Title: j.Title, Summary: j.Spec.summary(lang), Status: j.Status,
			Stage: tr(lang, j.Stage), Downloading: j.Stage == stageDownloading, Part: j.Part, Parts: j.Parts,
			Percent: j.Percent, Downloaded: j.Downloaded, Total: j.Total, Speed: j.Speed, ETA: j.ETA,
			QueuePos: pos[j], FileName: j.FileName, FileSize: j.FileSize, Error: j.Error.In(lang),
			Created: j.Created.UnixMilli(),
		}
		if j.Status == statusFinished {
			v.ExpiresIn = max(0, int64((m.cfg.retention-now.Sub(j.Ended))/time.Second))
		}
		out.Jobs = append(out.Jobs, v)
	}
	sort.Slice(out.Jobs, func(a, b int) bool {
		if out.Jobs[a].Created != out.Jobs[b].Created {
			return out.Jobs[a].Created > out.Jobs[b].Created
		}
		return out.Jobs[a].ID < out.Jobs[b].ID
	})
	return out
}

func (m *Manager) logLines(owner, id string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil || j.Owner != owner {
		return nil, errJobMissing
	}
	return append([]string{}, j.logLines...), nil
}

func (m *Manager) filePath(owner, id string) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil || j.Owner != owner || j.removed {
		return "", "", errJobMissing
	}
	if j.Status != statusFinished {
		return "", "", &userError{409, M("the file is not ready yet")}
	}
	return filepath.Join(j.home, j.FileName), j.FileName, nil
}

// housekeep deletes expired jobs and any job folder nobody owns.
func (m *Manager) housekeep(now time.Time) {
	var expired []string
	keep := map[string]bool{}
	m.mu.Lock()
	for id, j := range m.jobs {
		switch {
		case !j.active() && now.Sub(j.Ended) > m.cfg.retention:
			delete(m.jobs, id)
			m.setRAMHeldLocked(j, 0)
			expired = append(expired, j.dirs()...)
		case j.active():
			for _, d := range j.dirs() {
				keep[d] = true
			}
		case j.Status == statusFinished:
			keep[j.home] = true
		}
	}
	m.mu.Unlock()
	removeDirs(expired)
	for _, root := range []string{m.cfg.downloadDir, m.cfg.tempDir, m.cfg.ramDir} {
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			path := filepath.Join(root, e.Name())
			if !e.IsDir() || !jobDirRe.MatchString(e.Name()) || keep[path] {
				continue
			}
			// A folder created after the snapshot above belongs to a job that
			// just started; only remove folders that have been idle for a while.
			if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > 10*time.Minute {
				_ = os.RemoveAll(path)
			}
		}
	}
}

func (m *Manager) shutdown(timeout time.Duration) {
	m.mu.Lock()
	m.closed = true
	for _, j := range m.jobs {
		if j.Status == statusRunning && j.cancel != nil {
			j.killReason = M("the server was restarted")
			j.cancel()
		}
	}
	m.cond.Broadcast()
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

var ignoredOutputExts = map[string]bool{
	".part": true, ".ytdl": true, ".tmp": true, ".temp": true, ".json": true, ".description": true,
	".vtt": true, ".srt": true, ".ass": true, ".ssa": true, ".lrc": true, ".ttml": true,
	".srv1": true, ".srv2": true, ".srv3": true, ".json3": true,
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".mhtml": true,
}

// findOutputFile picks the finished media file: the largest regular file
// that is not a partial download, subtitle, thumbnail or metadata file.
func findOutputFile(dir string) (string, int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", 0
	}
	best, bestSize := "", int64(-1)
	for _, e := range entries {
		name := e.Name()
		lower := strings.ToLower(name)
		if !e.Type().IsRegular() || strings.HasPrefix(name, ".") || ignoredOutputExts[filepath.Ext(lower)] || strings.Contains(lower, ".part-frag") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.Size() > bestSize {
			best, bestSize = name, info.Size()
		}
	}
	return best, bestSize
}

// removeStaleJobDirs clears job folders left over from a previous run.
// Only folders named like ours are touched, so a misconfigured directory
// cannot wipe unrelated files.
func removeStaleJobDirs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() && jobDirRe.MatchString(e.Name()) {
			if os.RemoveAll(filepath.Join(dir, e.Name())) == nil {
				n++
			}
		}
	}
	if n > 0 {
		log.Printf("removed %d job folder(s) from a previous run in %s", n, dir)
	}
}

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"syscall"
	"time"

	docker "github.com/fsouza/go-dockerclient"
	log "github.com/go-pkgz/lgr"
	"github.com/jessevdk/go-flags"
	"github.com/pkg/errors"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/umputun/docker-logger/app/discovery"
	"github.com/umputun/docker-logger/app/logger"
	"github.com/umputun/docker-logger/app/syslog"
)

type cliOpts struct {
	DockerHost string `short:"d" long:"docker" env:"DOCKER_HOST" default:"unix:///var/run/docker.sock" description:"docker host"`

	EnableSyslog bool   `long:"syslog" env:"LOG_SYSLOG" description:"enable logging to syslog"`
	SyslogHost   string `long:"syslog-host" env:"SYSLOG_HOST" default:"127.0.0.1:514" description:"syslog host"`
	SyslogPrefix string `long:"syslog-prefix" env:"SYSLOG_PREFIX" default:"docker/" description:"syslog prefix"`

	EnableFiles   bool   `long:"files" env:"LOG_FILES" description:"enable logging to files"`
	MaxFileSize   int    `long:"max-size" env:"MAX_SIZE" default:"10" description:"size of log triggering rotation (MB)"`
	MaxFilesCount int    `long:"max-files" env:"MAX_FILES" default:"5" description:"number of rotated files to retain"`
	MaxFilesAge   int    `long:"max-age" env:"MAX_AGE" default:"30" description:"maximum number of days to retain"`
	MixErr        bool   `long:"mix-err" env:"MIX_ERR" description:"send error to std output log file"`
	FilesLocation string `long:"loc" env:"LOG_FILES_LOC" default:"logs" description:"log files locations"`

	Excludes        []string `short:"x" long:"exclude" env:"EXCLUDE" env-delim:"," description:"excluded container names"`
	Includes        []string `short:"i" long:"include" env:"INCLUDE" env-delim:"," description:"included container names"`
	IncludesPattern string   `short:"p" long:"include-pattern" env:"INCLUDE_PATTERN" description:"included container names regex pattern"`
	ExcludesPattern string   `short:"e" long:"exclude-pattern" env:"EXCLUDE_PATTERN" description:"excluded container names regex pattern"`
	ExtJSON         bool     `short:"j" long:"json" env:"JSON" description:"wrap message with JSON envelope"`
	Dbg             bool     `long:"dbg" env:"DEBUG" description:"debug mode"`
}

var revision = "unknown"

// resumeWindow is the age after which a stored resume point is pruned by the next one stored
const resumeWindow = time.Hour

// stopDrainWait is how long a stop waits for a stream that has written nothing to end by itself
const stopDrainWait = time.Second

// resumePoints keeps, by container ID, the unix second the container's next start reads on from instead
// of the last 10 lines: the last line written by a closed streamer, or the stop's second for one a stop
// closed before it had delivered anything. Discovery reports a removed container's destroy as a plain
// stop, so storing a point prunes the ones stored more than resumeWindow ago.
type resumePoints map[string]resumePoint

type resumePoint struct {
	since int64     // unix seconds to read on from
	kept  time.Time // when the point was stored
}

// keep stores the point for id unless it is zero, and prunes the points stored more than resumeWindow ago
func (r resumePoints) keep(id string, since int64, now time.Time) {
	for k, v := range r {
		if now.Sub(v.kept) > resumeWindow {
			delete(r, k)
		}
	}
	if since != 0 {
		r[id] = resumePoint{since: since, kept: now}
	}
}

// take returns the point for id, or zero if there is none, and forgets it
func (r resumePoints) take(id string) int64 {
	p := r[id]
	delete(r, id)
	return p.since
}

func main() {
	fmt.Printf("docker-logger %s\n", revision)

	var opts cliOpts
	parser := flags.NewParser(&opts, flags.Default)
	if err := unsetEmptyEnv(parser); err != nil {
		log.Printf("[ERROR] failed, %v", err)
		os.Exit(1)
	}
	if _, err := parser.Parse(); err != nil {
		os.Exit(1)
	}
	setupLog(opts.Dbg)

	ctx, cancel := context.WithCancel(context.Background())
	go func() { // catch signal and invoke graceful termination
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
		<-stop
		log.Printf("[WARN] interrupt signal")
		cancel()
	}()

	log.Printf("[INFO] options: %+v", opts)
	if err := do(ctx, &opts); err != nil {
		log.Printf("[ERROR] failed, %v", err)
		os.Exit(1)
	}
}

// unsetEmptyEnv unsets the empty env vars of boolean and integer options. a compose file passes a variable
// without a value as an empty one, which the parser reads as true for a boolean and rejects for an integer.
// text options keep theirs, as an empty prefix is a valid value.
func unsetEmptyEnv(parser *flags.Parser) error {
	for _, group := range parser.Groups() {
		for _, opt := range group.Options() {
			kind := opt.Field().Type.Kind()
			if kind != reflect.Bool && kind != reflect.Int {
				continue
			}
			key := opt.EnvKeyWithNamespace()
			if val, ok := os.LookupEnv(key); !ok || val != "" {
				continue
			}
			if err := os.Unsetenv(key); err != nil {
				return errors.Wrapf(err, "failed to unset empty %s", key)
			}
		}
	}
	return nil
}

func do(ctx context.Context, opts *cliOpts) error {
	opts.Includes = splitNames(opts.Includes)
	opts.Excludes = splitNames(opts.Excludes)

	if opts.Includes != nil && opts.IncludesPattern != "" {
		return errors.New("only single option Includes/IncludesPattern are allowed")
	}

	if opts.Includes != nil && opts.Excludes != nil {
		return errors.New("only single option Excludes/Includes are allowed")
	}

	if opts.Excludes != nil && opts.ExcludesPattern != "" {
		return errors.New("only single option Excludes/ExcludesPattern are allowed")
	}

	if opts.IncludesPattern != "" && opts.ExcludesPattern != "" {
		return errors.New("only single option IncludesPattern/ExcludesPattern are allowed")
	}

	if opts.Includes != nil && opts.ExcludesPattern != "" {
		return errors.New("only single option Includes/ExcludesPattern are allowed")
	}

	if opts.IncludesPattern != "" && opts.Excludes != nil {
		return errors.New("only single option IncludesPattern/Excludes are allowed")
	}

	if !opts.EnableFiles && !opts.EnableSyslog {
		return errors.New("at least one log destination must be enabled (files or syslog)")
	}

	if opts.EnableSyslog && !syslog.IsSupported() {
		return errors.New("syslog is not supported on this OS")
	}

	client, err := docker.NewClient(opts.DockerHost)
	if err != nil {
		return errors.Wrap(err, "failed to make docker client")
	}

	events, err := discovery.NewEventNotif(client, discovery.EventNotifOpts{
		Excludes:        opts.Excludes,
		Includes:        opts.Includes,
		IncludesPattern: opts.IncludesPattern,
		ExcludesPattern: opts.ExcludesPattern,
	})
	if err != nil {
		return errors.Wrap(err, "failed to make event notifier")
	}

	return runEventLoop(ctx, opts, events.Channel(), events.Err(), client)
}

// splitNames splits comma-separated names, trims spaces and drops the empty ones, it returns nil if none is left.
// the flags parser splits env values only, and passes an empty env var, like EXCLUDE=, as one empty name.
func splitNames(values []string) []string {
	var res []string
	for _, value := range values {
		for name := range strings.SplitSeq(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				res = append(res, name)
			}
		}
	}
	return res
}

func runEventLoop(ctx context.Context, opts *cliOpts, eventsCh <-chan discovery.Event,
	listenerErr <-chan error, logClient logger.LogClient) error {
	// the docker client delivers each event from its own goroutine, and the daemon replays the events
	// since the initial scan on subscription, so a container's events may come reordered or repeated.
	// started is the stamp of the latest start seen for the run the streamer follows, a stop stamped
	// before it belongs to an earlier run. Two orderings are not recovered: a start delivered after the
	// stop of the same run maps a streamer that exits at once and stays until the container's next
	// event, and a newer start that arrives while the streamer of the previous run is still ending
	// leaves the new run unlogged until the container's next start.
	type logStream struct {
		ls      *logger.LogStreamer
		started time.Time
	}
	logStreams := map[string]*logStream{}
	resume := resumePoints{}

	// new/started container detected
	procStart := func(event discovery.Event) {
		s, found := logStreams[event.ContainerID]
		if found && !s.ls.Exited() {
			// a running streamer is taken to follow the latest run, so a newer start only advances its stamp
			if event.TS.After(s.started) {
				s.started = event.TS
			}
			log.Printf("[DEBUG] ignore dbl-start %+v", event)
			return
		}
		if found {
			// the streamer ended with an earlier run, this start brings the container back
			log.Printf("[DEBUG] replace exited streamer for %+v", event)
			closeStreamer(s.ls, s.ls.ContainerName, opts.MixErr)
			delete(logStreams, event.ContainerID)
			resume.keep(event.ContainerID, s.ls.LastWrite(), time.Now())
		}

		logWriter, errWriter, err := makeLogWriters(opts, event.ContainerName, event.Group)
		if err != nil {
			log.Printf("[WARN] failed to create log writers for %s, %v", event.ContainerName, err)
			return
		}
		ls := &logger.LogStreamer{
			DockerClient:  logClient,
			ContainerID:   event.ContainerID,
			ContainerName: event.ContainerName,
			LogWriter:     logWriter,
			ErrWriter:     errWriter,
			Since:         resume.take(event.ContainerID),
		}
		ls.Go(ctx)
		logStreams[event.ContainerID] = &logStream{ls: ls, started: event.TS}
		log.Printf("[DEBUG] streaming for %d containers", len(logStreams))
	}

	procEvent := func(event discovery.Event) {
		if event.Status {
			procStart(event)
			return
		}

		// removed/stopped container detected
		s, found := logStreams[event.ContainerID]
		if !found {
			log.Printf("[DEBUG] close loggers event %+v for non-mapped container ignored", event)
			return
		}
		if event.TS.Before(s.started) {
			log.Printf("[DEBUG] close loggers event %+v older than the streamed run ignored", event)
			return
		}

		log.Printf("[DEBUG] close loggers for %+v", event)
		wroteBefore := s.ls.Wrote()
		if !wroteBefore && !s.ls.Exited() {
			// nothing delivered yet: the daemon ends a stopped container's stream once it has sent the
			// rest of the log, so closing at once would lose all of a short-lived run's output
			s.ls.WaitExit(stopDrainWait)
		}
		closedLive := !s.ls.Exited()
		closeStreamer(s.ls, event.ContainerName, opts.MixErr)
		delete(logStreams, event.ContainerID)
		point := s.ls.LastWrite()
		if !wroteBefore && closedLive {
			// still following a run that began after this stop, as a replayed stop finds at startup:
			// read it from the stop or the earlier point the stream started at, not the drain's lines
			point = event.TS.Unix()
			if s.ls.Since > 0 {
				point = s.ls.Since
			}
		}
		resume.keep(event.ContainerID, point, time.Now())
		log.Printf("[DEBUG] streaming for %d containers", len(logStreams))
	}

	closeAll := func() {
		for _, v := range logStreams {
			closeStreamer(v.ls, v.ls.ContainerName, opts.MixErr)
			log.Printf("[INFO] close logger stream for %s", v.ls.ContainerName)
		}
	}

	for {
		select {
		case <-ctx.Done():
			log.Print("[WARN] event loop terminated")
			closeAll()
			return nil
		case err := <-listenerErr:
			log.Printf("[ERROR] event listener failed, %v", err)
			closeAll()
			return err
		case event, ok := <-eventsCh:
			if !ok {
				log.Print("[WARN] events channel closed, terminating event loop")
				closeAll()
				// check if the listener sent a more specific error before closing the channel
				select {
				case err := <-listenerErr:
					return err
				default:
					return errors.New("events channel closed unexpectedly")
				}
			}
			log.Printf("[DEBUG] received event %+v", event)
			procEvent(event)
		}
	}
}

func closeStreamer(ls *logger.LogStreamer, name string, mixErr bool) {
	ls.Close()
	if e := ls.LogWriter.Close(); e != nil {
		log.Printf("[WARN] failed to close log writer for %s, %s", name, e)
	}
	if !mixErr {
		if e := ls.ErrWriter.Close(); e != nil {
			log.Printf("[WARN] failed to close err writer for %s, %s", name, e)
		}
	}
}

// makeLogWriters creates io.WriteCloser with rotated out and separate err files. Also adds writer for remote syslog
func makeLogWriters(opts *cliOpts, containerName, group string) (logWriter, errWriter io.WriteCloser, err error) {
	log.Printf("[DEBUG] create log writer for %s", strings.TrimPrefix(group+"/"+containerName, "/"))
	if !opts.EnableFiles && !opts.EnableSyslog {
		return nil, nil, errors.New("either files or syslog has to be enabled")
	}

	var logWriters []io.WriteCloser // collect log writers here, for MultiWriter use
	var errWriters []io.WriteCloser // collect err writers here, for MultiWriter use

	if opts.EnableFiles {
		logDir := opts.FilesLocation
		if group != "" {
			logDir = fmt.Sprintf("%s/%s", opts.FilesLocation, group)
		}
		if err := os.MkdirAll(logDir, 0o750); err != nil {
			return nil, nil, errors.Wrapf(err, "can't make directory %s", logDir)
		}

		logName := fmt.Sprintf("%s/%s.log", logDir, containerName)
		logFileWriter := &lumberjack.Logger{
			Filename:   logName,
			MaxSize:    opts.MaxFileSize, // megabytes
			MaxBackups: opts.MaxFilesCount,
			MaxAge:     opts.MaxFilesAge, // in days
			Compress:   true,
		}

		// use std writer for errors by default
		errFileWriter := logFileWriter
		errFname := logName

		if !opts.MixErr { // if writers not mixed make error writer
			errFname = fmt.Sprintf("%s/%s.err", logDir, containerName)
			errFileWriter = &lumberjack.Logger{
				Filename:   errFname,
				MaxSize:    opts.MaxFileSize, // megabytes
				MaxBackups: opts.MaxFilesCount,
				MaxAge:     opts.MaxFilesAge, // in days
				Compress:   true,
			}
		}

		logWriters = append(logWriters, logFileWriter)
		errWriters = append(errWriters, errFileWriter)
		log.Printf("[INFO] loggers created for %s and %s, max.size=%dM, max.files=%d, max.days=%d",
			logName, errFname, opts.MaxFileSize, opts.MaxFilesCount, opts.MaxFilesAge)
	}

	if opts.EnableSyslog && syslog.IsSupported() {
		syslogWriter, err := syslog.GetWriter(opts.SyslogHost, opts.SyslogPrefix, containerName)

		if err == nil {
			logWriters = append(logWriters, syslogWriter)
			errWriters = append(errWriters, writeNopCloser{syslogWriter}) // wrap to prevent double-close
		} else {
			log.Printf("[ERROR] can't connect to syslog, %v", err)
		}
	}

	if len(logWriters) == 0 {
		return nil, nil, errors.New("no log destinations available")
	}

	lw := logger.NewMultiWriterIgnoreErrors(logWriters...)
	ew := logger.NewMultiWriterIgnoreErrors(errWriters...)
	if opts.ExtJSON {
		lw = lw.WithExtJSON(containerName, group)
		ew = ew.WithExtJSON(containerName, group)
	}

	return lw, ew, nil
}

// writeNopCloser wraps an io.Writer with a no-op Close method.
// used to prevent double-close when the same writer (e.g., syslog) is shared between log and err MultiWriters.
type writeNopCloser struct {
	io.Writer
}

func (writeNopCloser) Close() error { return nil }

func setupLog(dbg bool) {
	if dbg {
		log.Setup(log.Debug, log.CallerFile, log.CallerFunc, log.Msec, log.LevelBraces)
		return
	}
	log.Setup(log.Msec, log.LevelBraces, log.CallerPkg)
}

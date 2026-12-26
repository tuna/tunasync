package worker

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	. "github.com/smartystreets/goconvey/convey"
	. "github.com/tuna/tunasync/internal"
)

type workTestFunc func(*Worker)

var managerPort = 5001
var workerPort = 5002

type haltTestManager struct {
	resume chan struct{}
	status MirrorStatus
}

func (m *haltTestManager) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		defer req.Body.Close()
		if strings.HasSuffix(req.URL.Path, "/schedules") {
			if m.resume != nil {
				<-m.resume
			}
		} else if err := json.NewDecoder(req.Body).Decode(&m.status); err != nil {
			return nil, err
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("[]"))}, nil
}

type failingHaltProvider struct{ cmdProvider }

func (*failingHaltProvider) Run(started chan empty) error {
	return errors.New("sync failed")
}

func newHaltTestWorker(manager *haltTestManager) (*Worker, *mirrorJob) {
	w := NewTUNASyncWorker(&Config{
		Global:  globalConfig{Name: "dut", Concurrent: 1},
		Manager: managerConfig{APIBase: "http://manager"},
	})
	w.httpClient = &http.Client{Transport: manager}
	provider := &failingHaltProvider{}
	provider.baseProvider.name = "mirror"
	provider.baseProvider.retry = 1
	return w, w.addJob(provider)
}

func TestHaltWithPendingStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := &haltTestManager{resume: make(chan struct{})}
		w, job := newHaltTestWorker(manager)
		w.managerChan = make(chan jobMessage, 1)

		exited := make(chan struct{})
		go func() {
			w.runSchedule()
			close(exited)
		}()
		// Hold the initial schedule upload so PreSyncing fills the channel
		// and Syncing blocks. The job still needs to report Failed to exit.
		synctest.Wait()
		job.ctrlChan <- jobStart
		synctest.Wait()
		go w.Halt()
		synctest.Wait()
		if job.State() != stateHalting || len(w.managerChan) != cap(w.managerChan) {
			t.Error("expected a halting job with a full status channel")
		}
		if w.L.TryLock() {
			w.L.Unlock()
		} else {
			t.Error("Halt held the worker lock while waiting for the job")
			// Free a slot so even a broken Halt can finish during cleanup.
			<-w.managerChan
		}
		close(manager.resume)
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Fatal("scheduler did not exit after the manager resumed")
		}
		if manager.status.Name != job.Name() || manager.status.Status != Failed {
			t.Fatalf("missing final failure status: %+v", manager.status)
		}
	})
}

func TestHaltBeforeSchedulerStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, job := newHaltTestWorker(&haltTestManager{})
		// A command arrived before the job had a receiver.
		job.ctrlChan <- jobStart
		w.Halt()
		w.Halt()
		w.runSchedule()
	})
}

func makeMockManagerServer(recvData chan interface{}) *gin.Engine {
	r := gin.Default()
	r.GET("/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"_infoKey": "pong"})
	})
	r.POST("/workers", func(c *gin.Context) {
		var _worker WorkerStatus
		c.BindJSON(&_worker)
		_worker.LastOnline = time.Now()
		_worker.LastRegister = time.Now()
		recvData <- _worker
		c.JSON(http.StatusOK, _worker)
	})
	r.POST("/workers/dut/schedules", func(c *gin.Context) {
		var _sch MirrorSchedules
		c.BindJSON(&_sch)
		recvData <- _sch
		c.JSON(http.StatusOK, empty{})
	})
	r.POST("/workers/dut/jobs/:job", func(c *gin.Context) {
		var status MirrorStatus
		c.BindJSON(&status)
		recvData <- status
		c.JSON(http.StatusOK, status)
	})
	r.GET("/workers/dut/jobs", func(c *gin.Context) {
		mirrorStatusList := []MirrorStatus{}
		c.JSON(http.StatusOK, mirrorStatusList)
	})

	return r
}

func startWorkerThenStop(cfg *Config, tester workTestFunc) {
	exitedChan := make(chan int)
	w := NewTUNASyncWorker(cfg)
	So(w, ShouldNotBeNil)
	go func() {
		w.Run()
		exitedChan <- 1
	}()

	tester(w)

	w.Halt()
	select {
	case exited := <-exitedChan:
		So(exited, ShouldEqual, 1)
	case <-time.After(2 * time.Second):
		So(0, ShouldEqual, 1)
	}

}
func sendCommandToWorker(workerURL string, httpClient *http.Client, cmd CmdVerb, mirror string) {
	workerCmd := WorkerCmd{
		Cmd:      cmd,
		MirrorID: mirror,
	}
	logger.Debugf("POST to %s with cmd %s", workerURL, cmd)
	_, err := PostJSON(workerURL, workerCmd, httpClient)
	So(err, ShouldBeNil)
}

func TestWorker(t *testing.T) {
	InitLogger(false, true, false)

	recvDataChan := make(chan interface{})
	_s := makeMockManagerServer(recvDataChan)
	httpServer := &http.Server{
		Addr:         "localhost:" + strconv.Itoa(managerPort),
		Handler:      _s,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	}
	go func() {
		err := httpServer.ListenAndServe()
		So(err, ShouldBeNil)
	}()
	// Wait for http server starting
	time.Sleep(500 * time.Millisecond)

	Convey("Worker should work", t, func(ctx C) {

		httpClient, err := CreateHTTPClient("")
		So(err, ShouldBeNil)

		workerPort++

		workerCfg := Config{
			Global: globalConfig{
				Name:       "dut",
				LogDir:     "/tmp",
				MirrorDir:  "/tmp",
				Concurrent: 2,
				Interval:   1,
			},
			Server: serverConfig{
				Hostname: "localhost",
				Addr:     "127.0.0.1",
				Port:     workerPort,
			},
			Manager: managerConfig{
				APIBase: "http://localhost:" + strconv.Itoa(managerPort),
			},
		}
		logger.Debugf("worker port %d", workerPort)
		Convey("with no job", func(ctx C) {
			dummyTester := func(*Worker) {
				registered := false
				for {
					select {
					case data := <-recvDataChan:
						if reg, ok := data.(WorkerStatus); ok {
							So(reg.ID, ShouldEqual, "dut")
							registered = true
							time.Sleep(500 * time.Millisecond)
							sendCommandToWorker(reg.URL, httpClient, CmdStart, "foobar")
						} else if sch, ok := data.(MirrorSchedules); ok {
							So(len(sch.Schedules), ShouldEqual, 0)
						}
					case <-time.After(2 * time.Second):
						So(registered, ShouldBeTrue)
						return
					}
				}
			}

			startWorkerThenStop(&workerCfg, dummyTester)
		})
		Convey("with one job", func(ctx C) {
			workerCfg.Mirrors = []mirrorConfig{
				{
					Name:     "job-ls",
					Provider: provCommand,
					Command:  "ls",
				},
			}

			dummyTester := func(*Worker) {
				url := ""
				jobRunning := false
				lastStatus := SyncStatus(None)
				for {
					select {
					case data := <-recvDataChan:
						if reg, ok := data.(WorkerStatus); ok {
							So(reg.ID, ShouldEqual, "dut")
							url = reg.URL
							time.Sleep(500 * time.Millisecond)
							sendCommandToWorker(url, httpClient, CmdStart, "job-ls")
						} else if sch, ok := data.(MirrorSchedules); ok {
							if !jobRunning {
								So(len(sch.Schedules), ShouldEqual, 1)
								So(sch.Schedules[0].MirrorName, ShouldEqual, "job-ls")
								So(sch.Schedules[0].NextSchedule,
									ShouldHappenBetween,
									time.Now().Add(-2*time.Second),
									time.Now().Add(1*time.Minute))
							}
						} else if status, ok := data.(MirrorStatus); ok {
							logger.Noticef("Job %s status %s", status.Name, status.Status.String())
							jobRunning = status.Status == PreSyncing || status.Status == Syncing
							So(status.Status, ShouldNotEqual, Failed)
							lastStatus = status.Status
						}
					case <-time.After(2 * time.Second):
						So(url, ShouldNotEqual, "")
						So(jobRunning, ShouldBeFalse)
						So(lastStatus, ShouldEqual, Success)
						return
					}
				}
			}

			startWorkerThenStop(&workerCfg, dummyTester)
		})
		Convey("with a ping for a scheduled job", func(ctx C) {
			workerCfg.Mirrors = []mirrorConfig{
				{
					Name:     "job-ping",
					Provider: provCommand,
					Command:  "ls",
				},
			}

			scheduled := 0
			pingTester := func(w *Worker) {
				for {
					select {
					case data := <-recvDataChan:
						if _, ok := data.(MirrorSchedules); ok {
							sendCommandToWorker(w.URL(), httpClient, CmdPing, "job-ping")
							scheduled = len(w.schedule.GetJobs())
							return
						}
					case <-time.After(2 * time.Second):
						return
					}
				}
			}

			startWorkerThenStop(&workerCfg, pingTester)
			So(scheduled, ShouldEqual, 1)
		})
		Convey("with several jobs", func(ctx C) {
			workerCfg.Mirrors = []mirrorConfig{
				{
					Name:     "job-ls-1",
					Provider: provCommand,
					Command:  "ls",
				},
				{
					Name:     "job-fail",
					Provider: provCommand,
					Command:  "non-existent-command-xxxx",
				},
				{
					Name:     "job-ls-2",
					Provider: provCommand,
					Command:  "ls",
				},
			}

			dummyTester := func(*Worker) {
				url := ""
				lastStatus := make(map[string]SyncStatus)
				nextSch := make(map[string]time.Time)
				for {
					select {
					case data := <-recvDataChan:
						if reg, ok := data.(WorkerStatus); ok {
							So(reg.ID, ShouldEqual, "dut")
							url = reg.URL
							time.Sleep(500 * time.Millisecond)
							sendCommandToWorker(url, httpClient, CmdStart, "job-fail")
							sendCommandToWorker(url, httpClient, CmdStart, "job-ls-1")
							sendCommandToWorker(url, httpClient, CmdStart, "job-ls-2")
						} else if sch, ok := data.(MirrorSchedules); ok {
							//So(len(sch.Schedules), ShouldEqual, 3)
							for _, item := range sch.Schedules {
								nextSch[item.MirrorName] = item.NextSchedule
							}
						} else if status, ok := data.(MirrorStatus); ok {
							logger.Noticef("Job %s status %s", status.Name, status.Status.String())
							jobRunning := status.Status == PreSyncing || status.Status == Syncing
							if !jobRunning {
								if status.Name == "job-fail" {
									So(status.Status, ShouldEqual, Failed)
								} else {
									So(status.Status, ShouldNotEqual, Failed)
								}
							}
							lastStatus[status.Name] = status.Status
						}
					case <-time.After(2 * time.Second):
						So(len(lastStatus), ShouldEqual, 3)
						So(len(nextSch), ShouldEqual, 3)
						return
					}
				}
			}

			startWorkerThenStop(&workerCfg, dummyTester)
		})
	})
}

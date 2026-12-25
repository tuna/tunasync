package worker

import (
	"sync"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestSchedule(t *testing.T) {

	Convey("MirrorJobSchedule should work", t, func(ctx C) {
		schedule := newScheduleQueue()

		Convey("When poping on empty schedule", func() {
			job := schedule.Pop()
			So(job, ShouldBeNil)
		})

		Convey("When adding some jobs", func() {
			c := cmdConfig{
				name: "schedule_test",
			}
			provider, _ := newCmdProvider(c)
			job := newMirrorJob(provider)
			sched := time.Now().Add(1 * time.Second)

			schedule.AddJob(sched, job)
			So(schedule.Pop(), ShouldBeNil)
			time.Sleep(1200 * time.Millisecond)
			So(schedule.Pop(), ShouldEqual, job)

		})
		Convey("When adding one job twice", func() {
			c := cmdConfig{
				name: "schedule_test",
			}
			provider, _ := newCmdProvider(c)
			job := newMirrorJob(provider)
			sched := time.Now().Add(1 * time.Second)

			schedule.AddJob(sched, job)
			schedule.AddJob(sched.Add(1*time.Second), job)

			So(schedule.Pop(), ShouldBeNil)
			time.Sleep(1200 * time.Millisecond)
			So(schedule.Pop(), ShouldBeNil)
			time.Sleep(1200 * time.Millisecond)
			So(schedule.Pop(), ShouldEqual, job)

		})
		Convey("When adding several jobs at the same time", func() {
			// e.g. after a restart of the worker, for all jobs which
			// have never been synced successfully
			sched := time.Time{}.Add(time.Hour)
			for _, name := range []string{"job-b", "job-a", "job-c"} {
				provider, _ := newCmdProvider(cmdConfig{name: name})
				schedule.AddJob(sched, newMirrorJob(provider))
			}
			So(len(schedule.GetJobs()), ShouldEqual, 3)
			So(schedule.Remove("job-b"), ShouldBeTrue)
			So(schedule.Pop().Name(), ShouldEqual, "job-a")
			So(schedule.Pop().Name(), ShouldEqual, "job-c")
			So(schedule.Pop(), ShouldBeNil)
		})
		Convey("When removing jobs", func() {
			c := cmdConfig{
				name: "schedule_test",
			}
			provider, _ := newCmdProvider(c)
			job := newMirrorJob(provider)
			sched := time.Now().Add(1 * time.Second)

			schedule.AddJob(sched, job)
			So(schedule.Remove("something"), ShouldBeFalse)
			So(schedule.Remove("schedule_test"), ShouldBeTrue)
			time.Sleep(1200 * time.Millisecond)
			So(schedule.Pop(), ShouldBeNil)
		})

	})
}

func TestScheduleSnapshotDuringUpdates(t *testing.T) {
	queue := newScheduleQueue()
	provider, err := newCmdProvider(cmdConfig{name: "scheduled"})
	if err != nil {
		t.Fatal(err)
	}
	job := newMirrorJob(provider)
	want := jobScheduleInfo{jobName: job.Name(), nextScheduled: time.Now()}
	queue.AddJob(want.nextScheduled, job)

	const updates = 100
	started := make(chan struct{})
	done := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		defer close(done)
		close(started)
		for range updates {
			queue.Remove(want.jobName)
			queue.AddJob(want.nextScheduled, job)
		}
	})
	defer writer.Wait()

	<-started
	for {
		jobs := queue.GetJobs()
		if len(jobs) != 0 && (len(jobs) != 1 || jobs[0] != want) {
			t.Fatalf("GetJobs() = %v, want an empty snapshot or [%v]", jobs, want)
		}

		// Take a snapshot before synchronizing with the completed writer.
		select {
		case <-done:
			return
		default:
		}
	}
}

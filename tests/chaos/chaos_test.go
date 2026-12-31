//go:build integration

// Package chaos는 Temporal과 워커를 멈췄다 살린 뒤, 관문이 받은 이벤트마다 실행과 게시가 정확히 하나인지 본다.
// 실행하는 법과 잰 결과는 README.md에 있다.
package chaos

import (
	"fmt"
	"testing"
	"time"
)

const (
	// 실행 자리의 임대(60초)보다 길어 임대가 끝난 자리의 회수까지 지난다.
	outage = 70 * time.Second
	// 임대가 끝나기 전에 워커가 돌아오는 경우다.
	blip = time.Second
)

func TestFaults(t *testing.T) {
	bin := build(t)
	server := newTemporal(t)

	t.Run("Temporal 중단", func(t *testing.T) {
		t.Parallel()
		s := newStack(t, bin, server.options)
		// 멈추는 순간 게시 하나, 모델 호출 둘, 자리를 기다리는 실행 하나가 있게 한다
		s.world.hold(1, publishing)
		s.world.hold(2, answering)
		s.world.hold(3, answering)
		for pr := 1; pr <= 3; pr++ {
			s.deliver(t, pr, "stored")
			s.world.await(t, pr)
		}
		s.deliver(t, 4, "stored")
		s.await(t, "4번이 자리를 기다림", "SELECT count(*) = 1 FROM slot WHERE NOT running")

		server.stop(t)
		if err := s.health(t); err == nil {
			t.Fatal("멈춘 Temporal에 연결됨")
		}
		for pr := 5; pr <= 7; pr++ {
			s.deliver(t, pr, "stored")
			s.deliver(t, pr, "duplicate") // 출처의 재전송
		}
		s.world.release()
		time.Sleep(outage)
		for pr := 5; pr <= 7; pr++ {
			if n := s.world.count(pr, answering); n != 0 {
				t.Errorf("Temporal이 멈춘 동안 %d번의 모델 호출 %d번", pr, n)
			}
		}
		server.start(t)
		s.check(t, 7)
	})

	for name, down := range map[string]time.Duration{"워커 강제 종료, 바로 재시작": blip, "워커 강제 종료, 임대가 끝난 뒤 재시작": outage} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStack(t, bin, sharedTemporal(t))
			s.world.hold(1, answering)
			s.world.hold(2, answering)
			for pr := 1; pr <= 2; pr++ {
				s.deliver(t, pr, "stored")
				s.world.await(t, pr)
			}
			s.deliver(t, 3, "stored")
			s.deliver(t, 4, "stored")
			s.await(t, "3번과 4번이 자리를 기다림", "SELECT count(*) = 2 FROM slot WHERE NOT running")

			s.killWorkers(t)
			s.world.release()
			s.deliver(t, 5, "stored")
			time.Sleep(down)
			s.startWorkers(t)
			s.check(t, 5)
			for pr := 1; pr <= 2; pr++ {
				if n := s.world.count(pr, answering); n != 2 {
					t.Errorf("%d번의 모델 호출 %d번. 죽은 워커의 것과 다시 한 것으로 2번이어야 함", pr, n)
				}
			}
		})
	}
}

// check는 실행 n개가 끝나기를 기다린 뒤 이벤트마다 실행, 게시, 기록이 하나인지 본다.
func (s *stack) check(t *testing.T, n int) {
	t.Helper()
	started := time.Now()
	waitFor(t, fmt.Sprintf("실행 %d개가 끝남", n), func() (bool, string) {
		runs := s.runs(t)
		return runs["Completed"] == int64(n) && len(runs) == 1, fmt.Sprint(runs)
	})
	t.Logf("되살린 뒤 %s에 모두 끝남", time.Since(started).Round(time.Second))
	s.recorder.stop() // 기록은 워커의 대기열에 있다가 나간다. 정상 종료하면 남은 것을 모두 보낸다

	for pr := 1; pr <= n; pr++ {
		calls, posts, records := s.world.count(pr, answering), s.world.count(pr, publishing), s.world.count(pr, recording)
		t.Logf("%d번: 모델 호출 %d, 게시 %d, 기록 %d", pr, calls, posts, records)
		if calls < 1 || posts != 1 || records != 1 {
			t.Errorf("%d번: 모델 호출 %d번, 게시 %d번, 기록 %d번. 게시와 기록은 한 번이어야 함", pr, calls, posts, records)
		}
	}
	if most := s.world.most(); most > concurrency {
		t.Errorf("동시에 도는 모델 호출이 %d개까지 늘어남. 상한은 %d", most, concurrency)
	}
	for what, query := range map[string]string{
		"저장한 이벤트":   "SELECT count(*) FROM inbox",
		"센 실행":      "SELECT count(*) FROM budget_run",
		"하루 실행 수":   "SELECT coalesce(sum(runs), 0) FROM budget_day",
		"결과를 남긴 게시": "SELECT count(*) FROM publication WHERE external_ref IS NOT NULL",
		"게시 기록의 행":  "SELECT count(*) FROM publication",
		"남은 자리와 대기": fmt.Sprintf("SELECT %d + count(*) FROM slot", n),
	} {
		if got := s.number(t, query); got != n {
			t.Errorf("%s %d, 기대값 %d", what, got, n)
		}
	}
}

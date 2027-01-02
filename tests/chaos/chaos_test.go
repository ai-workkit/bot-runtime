//go:build integration

// Package chaos는 Temporal, Postgres, 워커를 멈췄다 살린 뒤, 관문이 받은 이벤트마다 실행과 게시가 정확히 하나인지 본다.
// 실행하는 법과 잰 결과는 README.md에 있다.
package chaos

import (
	"fmt"
	"testing"
	"time"
)

// outage는 실행 자리의 임대(60초)보다 길다. 멈춘 동안 임대가 끝난 실행이 자리를 다시 얻는 데까지 본다.
const outage = 70 * time.Second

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

	// 주 노드가 바뀔 때 봇 쪽에서 보이는 것을 만든다. 커밋했지만 답이 오지 않고, 연결이 끊기고, 한동안 거부된다.
	t.Run("Postgres 중단", func(t *testing.T) {
		t.Parallel()
		s := newStack(t, bin, sharedTemporal(t))
		s.world.hold(1, publishing)
		s.world.hold(2, answering)
		s.world.hold(3, answering)
		for pr := 1; pr <= 3; pr++ {
			s.deliver(t, pr, "stored")
			s.world.await(t, pr)
		}
		s.deliver(t, 4, "stored")
		s.await(t, "4번이 자리를 기다림", "SELECT count(*) = 1 FROM slot WHERE NOT running")

		s.postgres.lose.Store("d-5")
		s.refuse(t, 5)
		s.postgres.cut(t)
		s.refuse(t, 6)
		if n := s.number(t, "SELECT count(*) FROM inbox"); n != 5 {
			t.Fatalf("저장한 이벤트 %d개. 답을 받지 못한 5번까지 5개여야 함", n)
		}
		s.world.release()
		time.Sleep(outage)
		s.postgres.open(t)
		s.deliver(t, 5, "duplicate") // 출처의 재전송
		s.deliver(t, 6, "stored")
		s.check(t, 6)
	})

	t.Run("워커 강제 종료, 바로 재시작", func(t *testing.T) {
		t.Parallel()
		s := busy(t, bin)
		s.workflows.kill(t)
		s.activities.kill(t)
		s.world.release()
		s.deliver(t, 5, "stored")
		s.startWorkers(t)
		s.check(t, 5)
		s.answeredTwice(t)
	})

	// 활동 워커만 죽어 자리를 반납할 쪽이 없다. 기다리던 실행은 임대가 끝난 자리를 회수해야 받는다.
	t.Run("활동 워커 강제 종료, 자리 회수 뒤 재시작", func(t *testing.T) {
		t.Parallel()
		s := busy(t, bin)
		var dead []string
		if err := s.conn.QueryRow(t.Context(), "SELECT array_agg(holder) FROM slot WHERE running").Scan(&dead); err != nil || len(dead) != concurrency {
			t.Fatalf("죽일 실행의 자리 %q, %v", dead, err)
		}
		s.activities.kill(t)
		s.world.release()
		s.deliver(t, 5, "stored")
		waitFor(t, "기다리던 실행이 죽은 실행의 자리를 받음", func() (bool, string) {
			var others int
			if err := s.conn.QueryRow(t.Context(), "SELECT count(*) FROM slot WHERE running AND holder <> ALL ($1)", dead).Scan(&others); err != nil {
				t.Fatal(err)
			}
			return others == concurrency, fmt.Sprint(others)
		})
		s.startActivities(t)
		s.check(t, 5)
		s.answeredTwice(t)
	})
}

// busy는 1번과 2번이 모델을 부르고 3번과 4번이 자리를 기다리는 stack이다.
func busy(t *testing.T, bin string) *stack {
	t.Helper()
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
	return s
}

func (s *stack) answeredTwice(t *testing.T) {
	t.Helper()
	for pr := 1; pr <= 2; pr++ {
		if n := s.world.count(pr, answering); n != 2 {
			t.Errorf("%d번의 모델 호출 %d번. 죽은 워커의 것과 다시 한 것으로 2번이어야 함", pr, n)
		}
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

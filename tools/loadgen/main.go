// loadgen은 로컬 관문에 합성 이벤트를 보내 ack 지연과 재전송 중복을 재고, 부하용 봇 정의를 만든다.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = `사용법:
  loadgen gateway -dir <새 폴더> [-url http://127.0.0.1:8080] [-listen 127.0.0.1:0] [-conns 16,64] [-dur 30s] [-runs 3] [-bots 3] [-wait 2m]
  loadgen bots -out <새 폴더> [-count 300]
`

// 종료 코드.
const (
	exitOK    = 0
	exitFail  = 1 // 재지 못했거나, 실패·늘어난 행·잃은 이벤트가 있어 지연을 결과로 쓸 수 없음
	exitUsage = 2
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "gateway":
			return runGateway(ctx, args[1:], stdout, stderr)
		case "bots":
			return runBots(args[1:], stdout, stderr)
		}
	}
	_, _ = io.WriteString(stderr, usage)
	return exitUsage
}

func runGateway(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var o options
	var conns string
	flags := flag.NewFlagSet("loadgen gateway", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.url, "url", "http://127.0.0.1:8080", "관문 주소. 루프백 IP만 받음")
	flags.StringVar(&o.listen, "listen", "127.0.0.1:0", "가짜 Slack의 프록시가 받을 주소. 루프백 IP만 받음")
	flags.StringVar(&o.dir, "dir", "", "관문에 줄 설정과 일회용 비밀값을 쓸 새 폴더")
	flags.StringVar(&conns, "conns", "16,64", "출처마다 답을 기다리는 요청 수. 쉼표로 구분")
	flags.DurationVar(&o.dur, "dur", 30*time.Second, "한 회차의 부하 시간")
	flags.IntVar(&o.runs, "runs", 3, "연결 수마다 되풀이할 횟수")
	flags.IntVar(&o.bots, "bots", minBots, "이벤트를 나눌 봇 수. bots -count와 같은 값")
	flags.DurationVar(&o.wait, "wait", 2*time.Minute, "관문이 붙기를 기다리는 시간")
	err := flags.Parse(args)
	if err == nil {
		o.conns, err = parseConns(conns)
	}
	if err == nil {
		err = o.check(flags.NArg())
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return exitUsage
	}
	db, err := openInbox(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return exitFail
	}
	defer db.close()
	if err := load(ctx, o, db.count, stdout, stderr); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return exitFail
	}
	return exitOK
}

func parseConns(list string) ([]int, error) {
	var conns []int
	for item := range strings.SplitSeq(list, ",") {
		n, err := strconv.Atoi(item)
		if err != nil || n < 1 || n > 1000 {
			return nil, fmt.Errorf("-conns: 1~1000의 정수가 아님: %q", item)
		}
		conns = append(conns, n)
	}
	return conns, nil
}

func (o options) check(extra int) error {
	switch {
	case extra > 0:
		return errors.New("모르는 인자가 있음")
	case o.dir == "":
		return errors.New("-dir가 필요")
	case o.dur <= 0 || o.wait <= 0 || o.runs < 1:
		return errors.New("-dur, -wait, -runs는 0보다 커야 함")
	}
	if err := checkCount(o.bots); err != nil {
		return fmt.Errorf("-bots: %w", err)
	}
	if err := checkURL(o.url); err != nil {
		return fmt.Errorf("-url: %w", err)
	}
	if err := checkAddress(o.listen); err != nil {
		return fmt.Errorf("-listen: %w", err)
	}
	return nil
}

func runBots(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("loadgen bots", flag.ContinueOnError)
	flags.SetOutput(stderr)
	out := flags.String("out", "", "정의와 설정을 쓸 새 폴더")
	count := flags.Int("count", 300, "만들 정의 수")
	err := flags.Parse(args)
	if err == nil {
		err = checkCount(*count)
	}
	if err == nil && (*out == "" || flags.NArg() > 0) {
		err = errors.New("-out이 필요하고 다른 인자는 받지 않음")
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return exitUsage
	}
	if err := writeBots(*out, *count); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return exitFail
	}
	_, _ = fmt.Fprintf(stdout, "정의 %d개: %s\n", *count, *out)
	return exitOK
}

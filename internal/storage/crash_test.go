package storage

import (
	"bufio"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

const crashEnv = "PULSE_TEST_CRASH_DB"

func crashTime(seq int) time.Time { return at(0, 0, 0).Add(time.Duration(seq) * 10 * time.Second) }

// TestCrashChild는 TestCrashRecovery가 자식 프로세스로 실행한다. 죽을 때까지
// 저장과 정리를 반복하며, 커밋이 끝난 순번을 출력한다.
func TestCrashChild(t *testing.T) {
	path := os.Getenv(crashEnv)
	if path == "" {
		t.Skip("only runs as a child of TestCrashRecovery")
	}
	b, err := OpenBolt(path)
	if err != nil {
		t.Fatal(err)
	}
	for seq := 0; ; seq++ {
		if _, err := b.Append(t.Context(), []Batch{cpuBatch(crashTime(seq), float64(seq))}); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Printf("committed %d\n", seq); err != nil {
			t.Fatal(err)
		}
		// 배치 40개마다 블록 하나를 정리해 정리 도중에도 죽게 한다.
		if seq%40 == 39 {
			if _, err := b.Maintain(t.Context(), MaintainRequest{Now: crashTime(seq).Add(2 * time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		// 요약 하나를 지우고 다시 채워, 채우는 도중에도 죽게 한다.
		if seq%70 == 69 {
			dropRollups(t, b, at(0, 0, 0))
			b.rolledUpTo = 0
			if _, err := b.Maintain(t.Context(), MaintainRequest{Now: at(0, 0, 0)}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestCrashRecovery(t *testing.T) {
	for round := range 20 {
		t.Run(strconv.Itoa(round), func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "pulse.db")
			last := runAndKill(t, path, 50+rand.IntN(300)) //nolint:gosec // 죽일 시점을 고르는 난수라 보안과 무관하다

			b := openTest(t, path)
			checkConsistent(t, b)
			points, err := b.Range(t.Context(), Query{Key: SeriesKey{"h", "cpu", ""}, From: at(0, 0, 0), To: crashTime(last + 1000)})
			if err != nil {
				t.Fatal(err)
			}
			// 출력 직전에 커밋된 배치가 하나 더 있을 수 있다.
			if len(points) < last+1 || len(points) > last+2 {
				t.Fatalf("%d points after %d committed batches", len(points), last+1)
			}
			for seq, p := range points {
				if !p.At.Equal(crashTime(seq)) || p.Avg != float64(seq) {
					t.Fatalf("point %d = %+v", seq, p)
				}
			}
			checkRollups(t, b)
			mustAppend(t, b, cpuBatch(crashTime(last+10), 1))
			maintainAll(t, b, MaintainRequest{Now: crashTime(last + 1000)})
			if n := checkRollups(t, b); n != 0 || bucketKeys(t, b, bucketRollup) == 0 {
				t.Errorf("%d blocks have no rollup after maintenance", n)
			}
		})
	}
}

// runAndKill은 자식이 count번째 커밋을 알린 뒤 무작위 시점에 SIGKILL하고,
// 마지막으로 커밋이 확인된 순번을 반환한다.
func runAndKill(t *testing.T, path string, count int) int {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrashChild$") //nolint:gosec // 테스트 바이너리 자신을 실행한다
	cmd.Env = append(os.Environ(), crashEnv+"="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	last := -1
	scanner := bufio.NewScanner(out)
	for scanner.Scan() {
		if _, err := fmt.Sscanf(scanner.Text(), "committed %d", &last); err != nil {
			t.Fatalf("child output %q: %v", scanner.Text(), err)
		}
		if last == count {
			delay := time.Duration(rand.IntN(2000)) * time.Microsecond //nolint:gosec // 죽일 시점을 고르는 난수라 보안과 무관하다
			time.AfterFunc(delay, func() {
				if err := cmd.Process.Kill(); err != nil {
					t.Errorf("kill: %v", err)
				}
			})
		}
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("child exited normally")
	}
	if last < count {
		t.Fatalf("child stopped early at %d", last)
	}
	return last
}

func checkConsistent(t *testing.T, b *Bolt) {
	t.Helper()
	err := b.db.View(func(tx *bbolt.Tx) error {
		for err := range tx.Check() {
			t.Errorf("consistency: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

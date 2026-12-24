// Command mockcpa serves the mock Management API for manual testing.
package main

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"cpa-quota-manager/tests/mock"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18317", "listen address")
	flag.Parse()
	now := time.Now()
	five, seven := now.Add(2*time.Hour), now.Add(70*time.Hour)
	acc := func(i int, f, s float64) *mock.Account {
		return &mock.Account{ID: fmt.Sprintf("claude-demo%d@example.com.json", i), Index: fmt.Sprintf("idx%d", i), Email: fmt.Sprintf("demo%d@example.com", i), Five: f, Seven: s, FiveReset: five, SevenReset: seven, UpdatedAt: now.Add(-time.Hour)}
	}
	list := []*mock.Account{acc(1, 22, 41), acc(2, 54, 63), acc(3, 71, 48), acc(4, 12, 86), acc(5, 5, 9)}
	list[4].Disabled = true
	bad := acc(6, 0, 0)
	bad.Status = 401
	s := mock.New("mock-management", append(list, bad)...)
	go func() {
		for range time.Tick(20 * time.Second) {
			s.Edit(func() { list[0].Five = 15 + rand.Float64()*20 })
		}
	}()
	fmt.Println("mock CLIProxyAPI on", *addr)
	fmt.Println(http.ListenAndServe(*addr, s))
}

package server

import (
	"context"
	"os"
	"sync/atomic"
	"testing"

	v1 "github.com/samyfodil/musql/cloud/gen/cloud/v1"
	"github.com/samyfodil/musql/cloud/state"
)

// TestClusterGroupElectionWhileEnding: a group placed again while its previous
// election closes gets the next one only once that one has closed and removed
// its raft state.
func TestClusterGroupElectionWhileEnding(t *testing.T) {
	cfgs := clusterConfigs(t, 3, "")
	if err := Init(context.Background(), cfgs[0], "admin@example.com", "admin-password"); err != nil {
		t.Fatal(err)
	}
	var during atomic.Pointer[func(string)]
	cfgs[0].groupEnding = func(id string) {
		if f := during.Swap(nil); f != nil {
			(*f)(id)
		}
	}
	nodes := startCluster(t, cfgs)
	acmeEverywhereAs(t, nodes, v1.DatabaseType_DATABASE_TYPE_PLAIN)
	ctx := context.Background()
	s := nodes[0].s
	d := need(s.Store().Database(ctx, orgID(nodes[0]), "app"))(t)
	g := need(s.Store().GroupByID(ctx, d.GroupID))(t)
	eventually(t, "the group's election", func() bool { return s.groupMaster(d) != nil })

	ran := make(chan error, 1)
	f := func(string) { ran <- s.groupElection(g) }
	during.Store(&f)
	s.endGroupElection(g.ID)
	select {
	case err := <-ran:
		t.Logf("election while ending: %v", err)
	default:
		t.Fatal("the election did not end")
	}
	// A later pass starts it, on a directory of its own.
	eventually(t, "the group's next election", func() bool { return s.groupMaster(d) != nil })
	if _, err := os.Stat(s.groupRaftDir(g.ID)); err != nil {
		t.Fatalf("the election's raft state: %v", err)
	}
	eventually(t, "a master for app", func() bool { return writers(nodes, d) == 1 })
	nodes[0].exec("/db/acme/app", nodes[0].admin, "CREATE TABLE t(a)", "INSERT INTO t VALUES (1)")
}

func writers(nodes []*clusterNode, d *state.Database) (n int) {
	for _, node := range nodes {
		if e := node.s.groupMaster(d); e != nil && e.Writer() {
			n++
		}
	}
	return n
}

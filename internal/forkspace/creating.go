package forkspace

import (
	"encoding/json"
	"path/filepath"
)

// creatingSuffix ends the name of the record that fork <name> is being made. It is there from before
// the clone until the workspace has everything a fork needs, so a co:op killed in between leaves it,
// and the half-made folder at the fork's name is never taken for a finished fork.
const creatingSuffix = ".creating.json"

// BeginCreation records that fork name's workspace is being made. The caller holds the lifecycle lock
// until FinishCreation. The workspace's path lets GoneForkRecords tell whose record it is.
func BeginCreation(repo, name string) error {
	data, err := json.Marshal(map[string]string{"workspace": Workspace(repo, name)})
	if err != nil {
		return err
	}
	return replaceStateFile(repo, name+creatingSuffix, append(data, '\n'))
}

// FinishCreation removes that record: the workspace is complete, or its failed creation removed it.
func FinishCreation(repo, name string) error {
	return removeStateFile(repo, name+creatingSuffix)
}

// CreationUnfinished reports whether fork name has a workspace whose creation did not finish: it was
// interrupted, or still runs in the process that holds the lifecycle lock.
func CreationUnfinished(repo, name string) bool {
	return pathExists(filepath.Join(StateDir(repo), name+creatingSuffix)) && !WorkspaceGone(repo, name)
}

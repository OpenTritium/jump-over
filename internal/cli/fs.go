package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/OpenTritium/jump-over/internal/model"
)

// ---------------- fs (ls/stat/get/put/mkdir/mv/rm) ----------------

type fsCmd struct {
	List   fsListCmd   `cmd:"" name:"ls" help:"List a remote directory."`
	Stat   fsStatCmd   `cmd:"" name:"stat" help:"Show one remote path."`
	Get    fsGetCmd    `cmd:"" name:"get" help:"Download a remote file to this machine (the daemon host)."`
	Put    fsPutCmd    `cmd:"" name:"put" help:"Upload a file from this machine (the daemon host) to the asset."`
	Mkdir  fsMkdirCmd  `cmd:"" name:"mkdir" help:"Create a remote directory."`
	Move   fsMoveCmd   `cmd:"" name:"mv" help:"Rename or move a remote path."`
	Remove fsRemoveCmd `cmd:"" name:"rm" help:"Delete a remote file or directory."`
}

type fsListCmd struct {
	Session   string `arg:"" help:"Session id (or '-')."`
	Path      string `arg:"" default:"/" help:"Absolute remote path (inside the asset's SFTP virtual root)."`
	Recursive bool   `help:"Include descendants recursively; read-only and never follows symlinks."`
}

func (c *fsListCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	res, err := env.Files(env.ctx, id, model.FileRequest{Action: "ls", Path: c.Path, Recursive: c.Recursive})
	if err != nil {
		return err
	}
	return env.emit(res.Files)
}

type fsStatCmd struct {
	Session string `arg:"" help:"Session id (or '-')."`
	Path    string `arg:"" help:"Absolute remote path."`
}

func (c *fsStatCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	res, err := env.Files(env.ctx, id, model.FileRequest{Action: "stat", Path: c.Path})
	if err != nil {
		return err
	}
	return env.emit(res.File)
}

type fsGetCmd struct {
	Session   string   `arg:"" help:"Session id (or '-')."`
	Path      string   `arg:"" help:"Absolute remote source path (file, or directory with --recursive)."`
	LocalPath string   `arg:"" help:"Destination path on this machine; made absolute before the call."`
	Overwrite bool     `help:"Allow replacing an existing local file (never silent)."`
	Recursive bool     `help:"Download a remote directory tree into the local destination."`
	Wait      duration `default:"5s" help:"Bounded wait; a running transfer handle is returned on expiry."`
}

func (c *fsGetCmd) Run(env *cmdEnv) error {
	return transfer(env, c.Session, c.LocalPath, c.Wait, func(abs string) model.FileRequest {
		return model.FileRequest{Action: "get", Path: c.Path, LocalPath: abs, Overwrite: c.Overwrite, Recursive: c.Recursive}
	})
}

type fsPutCmd struct {
	Session   string   `arg:"" help:"Session id (or '-')."`
	LocalPath string   `arg:"" help:"Source path on this machine; made absolute before the call."`
	Path      string   `arg:"" help:"Absolute remote destination path."`
	Overwrite bool     `help:"Allow replacing an existing remote file (never silent)."`
	Recursive bool     `help:"Upload a local directory tree into the remote destination."`
	Wait      duration `default:"5s" help:"Bounded wait; a running transfer handle is returned on expiry."`
}

func (c *fsPutCmd) Run(env *cmdEnv) error {
	return transfer(env, c.Session, c.LocalPath, c.Wait, func(abs string) model.FileRequest {
		return model.FileRequest{Action: "put", Path: c.Path, LocalPath: abs, Overwrite: c.Overwrite, Recursive: c.Recursive}
	})
}

// transfer issues one get/put FileRequest with an absolute local path and an
// explicit wait; the result carries either the final or a running operation.
func transfer(env *cmdEnv, session, localPath string, wait duration, build func(string) model.FileRequest) error {
	id, err := env.resolveSession(session)
	if err != nil {
		return err
	}
	abs, err := absoluteLocal(localPath)
	if err != nil {
		return err
	}
	req := build(abs)
	req.WaitMS = wait.Duration().Milliseconds()
	res, err := env.Files(env.ctx, id, req)
	if err != nil {
		return err
	}
	if err := env.emit(res); err != nil {
		return err
	}
	return operationExit(env, res.Operation)
}

type fsMkdirCmd struct {
	Session string `arg:"" help:"Session id (or '-')."`
	Path    string `arg:"" help:"Absolute remote directory to create."`
}

func (c *fsMkdirCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	res, err := env.Files(env.ctx, id, model.FileRequest{Action: "mkdir", Path: c.Path})
	if err != nil {
		return err
	}
	return env.emit(res)
}

type fsMoveCmd struct {
	Session     string `arg:"" help:"Session id (or '-')."`
	Path        string `arg:"" help:"Absolute remote source path."`
	Destination string `arg:"" help:"Absolute remote destination path."`
	Overwrite   bool   `help:"Allow replacing an existing destination when the transport supports atomic rename."`
}

func (c *fsMoveCmd) Run(env *cmdEnv) error {
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	res, err := env.Files(env.ctx, id, model.FileRequest{Action: "mv", Path: c.Path, Destination: c.Destination, Overwrite: c.Overwrite})
	if err != nil {
		return err
	}
	return env.emit(res)
}

type fsRemoveCmd struct {
	Session   string `arg:"" help:"Session id (or '-')."`
	Path      string `arg:"" help:"Absolute remote path to delete."`
	Recursive bool   `help:"Required to delete any directory, including an empty one."`
	Confirm   bool   `help:"Required confirmation; deletion is refused without it."`
}

func (c *fsRemoveCmd) Run(env *cmdEnv) error {
	if !c.Confirm {
		return failure("refusing to delete %s without --confirm; re-run with --confirm", c.Path)
	}
	id, err := env.resolveSession(c.Session)
	if err != nil {
		return err
	}
	res, err := env.Files(env.ctx, id, model.FileRequest{Action: "rm", Path: c.Path, Recursive: c.Recursive, Confirm: true})
	if err != nil {
		return err
	}
	return env.emit(res)
}

// absoluteLocal resolves a CLI-side path against the CLI working directory:
// the daemon may run with a different cwd, so local paths must be absolute.
func absoluteLocal(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("local path is required")
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve working directory: %w", err)
	}
	return filepath.Join(wd, p), nil
}

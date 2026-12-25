package app

import (
	"cmp"
	"context"
	"io/fs"
	"path"
	"slices"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

func (a *App) listDirHelper() (thumbhelper.Session, uint64, bool) {
	if a == nil || a.closed || !a.thumbActive || a.thumbSession == nil || a.Phase.Peek() != PhaseConnected {
		return nil, 0, false
	}
	sess := a.thumbSession
	if !helperHasCapability(sess, thumbhelper.CapListDir) {
		return nil, 0, false
	}
	if _, ok := sess.(thumbhelper.DirLister); !ok {
		return nil, 0, false
	}
	return sess, a.thumbEpoch, true
}

func dirEntryToRemote(dir string, e thumbhelper.DirEntry) remote.Entry {
	perm := fs.FileMode(e.Mode & 0o7777)
	out := remote.Entry{
		Path: path.Join(dir, e.Name), Name: e.Name, Size: int64(e.Size),
		ModTime: time.Unix(e.MtimeSecs, int64(e.MtimeNS)),
	}
	switch e.Kind {
	case thumbhelper.DirKindDir:
		out.IsDir = true
		out.Type = "dir"
		out.Mode = fs.ModeDir | perm
	case thumbhelper.DirKindSymlink:
		out.IsSymlink = true
		out.Type = "symlink"
		out.Mode = fs.ModeSymlink | perm
	case thumbhelper.DirKindFile:
		out.Type = "file"
		out.Mode = perm
	default:
		out.Type = "other"
		out.Mode = fs.ModeIrregular | perm
	}
	return out
}

func (a *App) listEntries(ctx context.Context, fsys remote.FS, target string, sess thumbhelper.Session, epoch uint64) ([]remote.Entry, error) {
	if sess != nil {
		if provider, ok := sess.(thumbhelper.DirLister); ok {
			res, herr := provider.ListDir(ctx, target)
			if herr == nil && res.Status == thumbhelper.StatusOK {
				entries := make([]remote.Entry, 0, len(res.Entries))
				for _, e := range res.Entries {
					entries = append(entries, dirEntryToRemote(target, e))
				}
				res.Entries = nil
				slices.SortFunc(entries, func(a, b remote.Entry) int { return cmp.Compare(a.Name, b.Name) })
				return entries, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if herr != nil {
				if thumbhelper.IsFatal(herr) {
					fatalErr := herr
					a.dispatch(func() {
						if !a.closed && epoch == a.thumbEpoch {
							a.handleThumbnailFatal(epoch, fatalErr)
						}
					})
				} else if remote.IsCanceled(herr) {
					return nil, herr
				}
			}
			// Any per-request status or protocol-less helper failure falls
			// back to the existing main-SFTP listing and cancellation rules.
		}
	}
	return fsys.List(ctx, target)
}

package nfs

import "io"

type nfs4RenameArgs struct {
	OldName string
	NewName string
}

type nfs4RenameRes struct {
	Source nfs4ChangeInfo
	Target nfs4ChangeInfo
}

// nfs4OnRename moves OldName in the saved directory to NewName in the
// current one.
func nfs4OnRename(c *nfs4Compound, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4RenameArgs
	if status := nfs4Decode(args, &req); status != nfs4OK {
		return status
	}
	if c.saved == nil {
		return nfs4ErrNoFileHandle
	}
	source := c.saved
	target, status := c.requireCurrent()
	if status != nfs4OK {
		return status
	}
	if status := nfs4Component(req.OldName); status != nfs4OK {
		return status
	}
	if status := nfs4Component(req.NewName); status != nfs4OK {
		return status
	}
	if status := source.ensureDir(); status != nfs4OK {
		return status
	}
	if status := target.ensureDir(); status != nfs4OK {
		return status
	}
	if status := source.ensureWritable(); status != nfs4OK {
		return status
	}
	if status := target.ensureWritable(); status != nfs4OK {
		return status
	}

	// A client may hold handles for the entry and, for a directory, for
	// everything below it. A HandleRenamer moves them to the new path, so
	// they keep naming the moved files; otherwise the entry's own handle is
	// invalidated and answers NFS4ERR_STALE, sending the client to look the
	// new name up. (Changed for davdrive; see ../go-nfs-UPSTREAM.md.)
	renamer, moves := c.handler.(HandleRenamer)
	var oldHandle []byte
	if !moves {
		oldHandle = c.handler.ToHandle(source.fs, source.child(req.OldName))
	}
	sourceBefore := source.changeID()
	targetBefore := target.changeID()
	oldPath := nfs4Join(source.fs, source.child(req.OldName))
	newPath := nfs4Join(target.fs, target.child(req.NewName))
	if err := source.fs.Rename(oldPath, newPath); err != nil {
		return nfs4StatusFromErr(err)
	}
	// Open and lock state is kept by path; it moves with the files.
	c.w.Server.nfs4State().renamePath(oldPath, newPath)
	if moves {
		if err := renamer.RenameHandles(source.fs, source.child(req.OldName), target.child(req.NewName)); err != nil {
			return nfs4ErrServerFault
		}
	} else if err := c.handler.InvalidateHandle(source.fs, oldHandle); err != nil {
		return nfs4ErrServerFault
	}
	return nfs4Encode(res, nfs4RenameRes{
		Source: nfs4ChangeInfo{Before: sourceBefore, After: source.changeID()},
		Target: nfs4ChangeInfo{Before: targetBefore, After: target.changeID()},
	})
}

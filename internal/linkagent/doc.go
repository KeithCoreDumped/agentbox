/*
Package linkagent delegates cache hardlinks to a per-user host process.

The container-side launcher is untrusted. Each registered Unix socket fixes
its source layers, source layout and target mount mappings. The broker checks
peer credentials, overlay visibility, openat2 resolution and container access
on every request; links use pinned source and destination directory fds.

Archive preflight is an installation consistency optimization, not an access
control decision. Results are kept per (archive, target device) for 30
seconds and are invalidated by the host upper/lower archive directories'
device, inode, mode and modification time. Concurrent requests for one key
wait for a single walk; other archives proceed. Nested file content,
ownership and permission changes need not modify these directory keys, and
coarse directory mtimes may miss quick adds or removes. Cache maintenance must therefore not race an install
if whole-wheel consistency is required. A concurrent modification can make a
later request fail after earlier links succeeded, just as native uv can fail
when cache files disappear during installation. Each later request still
checks the opened inode and destination; stale preflight never grants access.
There is no FUSE traversal or merged metadata lookup in this cache.
*/
package linkagent

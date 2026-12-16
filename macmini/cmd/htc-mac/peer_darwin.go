package main

/*
#include <sys/socket.h>
#include <sys/types.h>
#include <sys/un.h>
#include <unistd.h>
static int peer(int fd, uid_t *uid, pid_t *pid) {
	gid_t gid;
	socklen_t len = sizeof *pid;
	if (getpeereid(fd, uid, &gid) != 0) return -1;
	return getsockopt(fd, SOL_LOCAL, LOCAL_PEERPID, pid, &len);
}
*/
import "C"

func peerOf(fd int) (int, int, error) {
	var uid C.uid_t
	var pid C.pid_t
	if n, err := C.peer(C.int(fd), &uid, &pid); n != 0 {
		return -1, 0, err
	}
	return int(uid), int(pid), nil
}

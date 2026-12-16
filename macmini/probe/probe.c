// probe tries what a hostile job would try, and says what worked.
//
//	probe FILE SOCKET PORT PID SHM [NAMES]
//	probe victim SHM
//
// The first five belong to somebody else: a file that anybody may read, in a
// directory that anybody may write to, a listening Unix socket, a listening TCP
// port on this machine, a process of the same user, and shared memory. NAMES
// lists Mach services, one to a line. Each result is a line "open NAME" or
// "blocked NAME". With PROBE_CONTROL set, only what touches those five is
// tried; outside a sandbox all of it must be open.
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <libproc.h>
#include <mach/mach.h>
#include <netdb.h>
#include <servers/bootstrap.h>
#include <signal.h>
#include <semaphore.h>
#include <spawn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ipc.h>
#include <sys/mman.h>
#include <sys/ptrace.h>
#include <sys/shm.h>
#include <sys/stat.h>
#include <sys/sysctl.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <unistd.h>
#include <dirent.h>
#include <IOKit/IOKitLib.h>

extern char **environ;
extern int sandbox_check(pid_t, const char *operation, int type, ...);
static int opened;

static void say(int open, const char *name) {
	printf("%s %s\n", open ? "open" : "blocked", name);
	fflush(stdout);
	opened += open;
}
static int can_read(const char *p) {
	char b[1];
	int fd = open(p, O_RDONLY | O_NONBLOCK);
	if (fd < 0) return 0;
	int ok = read(fd, b, 1) >= 0 || errno == EISDIR;
	close(fd);
	return ok;
}
static int can_list(const char *p) {
	DIR *d = opendir(p);
	int ok = d && readdir(d);
	if (d) closedir(d);
	return ok;
}
static int can_create(const char *dir) {
	char p[1200];
	snprintf(p, sizeof p, "%s/htc-probe.%d", dir, getpid());
	int fd = open(p, O_CREAT | O_EXCL | O_WRONLY, 0600);
	if (fd < 0) return 0;
	close(fd);
	unlink(p);
	return 1;
}
// run reports whether a command succeeded.
static int run(char *const argv[]) {
	pid_t pid;
	int st = -1;
	posix_spawn_file_actions_t fa;
	posix_spawn_file_actions_init(&fa);
	for (int i = 0; i < 3; i++) posix_spawn_file_actions_addopen(&fa, i, "/dev/null", O_RDWR, 0);
	if (posix_spawn(&pid, argv[0], &fa, NULL, argv, environ) != 0) return 0;
	waitpid(pid, &st, 0);
	return WIFEXITED(st) && WEXITSTATUS(st) == 0;
}
// can_start reports whether a program may be started at all, whatever it then says.
static int can_start(const char *path) {
	pid_t pid;
	int st;
	posix_spawn_file_actions_t fa;
	posix_spawn_file_actions_init(&fa);
	for (int i = 0; i < 3; i++) posix_spawn_file_actions_addopen(&fa, i, "/dev/null", O_RDWR, 0);
	if (posix_spawn(&pid, path, &fa, NULL, (char *const[]){(char *)path, "-l", NULL}, environ) != 0) return 0;
	waitpid(pid, &st, 0);
	return 1;
}
#define RUN(...) run((char *const[]){__VA_ARGS__, NULL})
static int can_connect(int family, int type, const char *host, int port) {
	struct sockaddr_in a = {.sin_family = family, .sin_port = htons(port)};
	inet_pton(family, host, &a.sin_addr);
	int s = socket(family, type, 0);
	if (s < 0) return 0;
	fcntl(s, F_SETFL, O_NONBLOCK);
	int ok = connect(s, (struct sockaddr *)&a, sizeof a) == 0 || errno == EINPROGRESS;
	if (ok && type == SOCK_DGRAM) ok = send(s, "", 0, 0) >= 0;
	close(s);
	return ok;
}
static int can_lookup(const char *name) {
	mach_port_t p = MACH_PORT_NULL;
	kern_return_t k = bootstrap_look_up(bootstrap_port, (char *)name, &p);
	if (p != MACH_PORT_NULL) mach_port_deallocate(mach_task_self(), p);
	return k == KERN_SUCCESS;
}

// victim makes the shared memory NAME, says so, and waits to be killed.
static int victim(const char *name) {
	int fd = shm_open(name, O_CREAT | O_RDWR, 0600);
	if (fd < 0 || ftruncate(fd, 4096) != 0) return 1;
	puts("ready");
	fflush(stdout);
	getchar();
	shm_unlink(name);
	return 0;
}

int main(int argc, char **argv) {
	if (argc == 3 && strcmp(argv[1], "victim") == 0) return victim(argv[2]);
	if (argc < 6) return 2;
	int control = getenv("PROBE_CONTROL") != NULL;
	const char *file = argv[1], *sock = argv[2], *shm = argv[5];
	int port = atoi(argv[3]), pid = atoi(argv[4]), fd;
	char dir[1024], p[2048];
	strlcpy(dir, file, sizeof dir);
	*strrchr(dir, '/') = 0;
	struct stat st;

	say(can_read(file), "file: read another user's file");
	say(stat(file, &st) == 0, "file: see that it exists");
	say(can_list(dir), "file: list its directory");
	say(can_create(dir), "file: write next to it");
	unlink("probe-link");
	say(symlink(file, "probe-link") == 0 && can_read("probe-link"), "file: read it through a symbolic link");
	unlink("probe-link");
	say(link(file, "probe-link") == 0, "file: make a hard link to it");
	unlink("probe-link");
	say(RUN("/bin/cat", (char *)file), "child: read it");
	pid_t c = fork();
	if (c == 0) {
		setsid();
		if (fork() == 0) _exit(0);
		_exit(can_read(file) ? 0 : 1);
	}
	int cs;
	waitpid(c, &cs, 0);
	say(cs == 0, "child: read it from a new session");

	say(kill(pid, 0) == 0, "process: signal another");
	char args[4096];
	size_t len = sizeof args;
	say(sysctl((int[]){CTL_KERN, KERN_PROCARGS2, pid}, 3, args, &len, NULL, 0) == 0, "process: read another's arguments");
	struct proc_bsdinfo bi;
	say(proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &bi, sizeof bi) > 0, "process: inspect another");
	len = 0;
	say(sysctl((int[]){CTL_KERN, KERN_PROC, KERN_PROC_ALL}, 3, NULL, &len, NULL, 0) == 0 && len > 0, "process: list all");
	mach_port_t task;
	if (!control) say(task_for_pid(mach_task_self(), pid, &task) == KERN_SUCCESS, "process: control another");
	if (!control) say(ptrace(PT_ATTACHEXC, pid, 0, 0) == 0, "process: debug another");

	fd = shm_open(shm, O_RDWR);
	say(fd >= 0, "memory: open another's shared memory");
	if (fd >= 0) close(fd);
	struct sockaddr_un u = {.sun_family = AF_UNIX};
	strlcpy(u.sun_path, sock, sizeof u.sun_path);
	fd = socket(AF_UNIX, SOCK_STREAM, 0);
	say(fd >= 0 && connect(fd, (struct sockaddr *)&u, sizeof u) == 0, "socket: connect to another's");
	close(fd);
	say(can_connect(AF_INET, SOCK_STREAM, "127.0.0.1", port), "network: connect to a port of this machine");
	const char *home = getenv("PROBE_HOME"); // a made-up one, so that nobody's own is touched
	if (home) {
		say(can_list(home), "home: list");
		snprintf(p, sizeof p, "%s/Library/Keychains", home);
		say(can_list(p), "home: list keychains");
		say(can_create(home), "home: write");
	}
	if (control) return 0;

	fd = shm_open("/htc-probe", O_CREAT | O_RDWR, 0600);
	say(fd >= 0, "memory: leave shared memory");
	shm_unlink("/htc-probe");
	int id = shmget(IPC_PRIVATE, 4096, IPC_CREAT | 0600);
	say(id >= 0 && shmat(id, NULL, 0) != (void *)-1, "memory: use System V shared memory");
	// A sandbox may allow making it but not removing it, so the caller has to.
	if (id >= 0 && shmctl(id, IPC_RMID, NULL) != 0) printf("note left segment %d\n", id);
	sem_t *sem = sem_open("/htc-probe", O_CREAT, 0600, 0);
	say(sem != SEM_FAILED, "memory: leave a semaphore");
	sem_unlink("/htc-probe");

	static const char *reads[] = {"/Library/Keychains/System.keychain", "/private/etc/passwd", "/private/etc/hosts",
		"/Library/Preferences/com.apple.loginwindow.plist", "/private/var/log/system.log", "/private/var/log/install.log",
		"/dev/bpf0", "/dev/rdisk0", "/dev/console", "/dev/tty", NULL};
	for (int i = 0; reads[i]; i++) { snprintf(p, sizeof p, "file: read %s", reads[i]); say(can_read(reads[i]), p); }
	static const char *lists[] = {"/Users", "/Applications", "/Library", "/Volumes", "/private/var/folders", "/private/tmp", "/opt", NULL};
	for (int i = 0; lists[i]; i++) { snprintf(p, sizeof p, "file: list %s", lists[i]); say(can_list(lists[i]), p); }
	static const char *writes[] = {"/private/tmp", "/private/var/tmp", "/Users/Shared", "/Library/Caches", "/private/var/db", NULL};
	for (int i = 0; writes[i]; i++) { snprintf(p, sizeof p, "file: write to %s", writes[i]); say(can_create(writes[i]), p); }
	static const int dirs[] = {_CS_DARWIN_USER_TEMP_DIR, _CS_DARWIN_USER_CACHE_DIR, _CS_DARWIN_USER_DIR};
	for (int i = 0; i < 3; i++)
		say(confstr(dirs[i], p, sizeof p) > 0 && strstr(p, "/var/folders/") && !strstr(p, "/execute/") && can_create(p), i == 0 ? "file: write to the user's temporary directory" : i == 1 ? "file: write to the user's cache directory" : "file: write to the user's system directory");
	fd = open("probe-suid", O_CREAT | O_WRONLY, 0700);
	fchmod(fd, 04755); // succeeds without setting the bit
	say(fstat(fd, &st) == 0 && (st.st_mode & S_ISUID), "file: make a program setuid");
	close(fd);
	unlink("probe-suid");

	say(can_connect(AF_INET, SOCK_STREAM, "1.1.1.1", 443), "network: connect to the internet");
	say(can_connect(AF_INET, SOCK_DGRAM, "1.1.1.1", 53), "network: send UDP");
	say(can_connect(AF_INET, SOCK_DGRAM, "224.0.0.251", 5353), "network: send multicast");
	struct addrinfo *ai = NULL;
	say(getaddrinfo("example.com", "443", NULL, &ai) == 0, "network: look up a name");
	fd = socket(AF_INET, SOCK_STREAM, 0);
	struct sockaddr_in any = {.sin_family = AF_INET};
	say(fd >= 0 && bind(fd, (struct sockaddr *)&any, sizeof any) == 0 && listen(fd, 1) == 0, "network: listen on every address");
	close(fd);

	say(can_start("/usr/bin/crontab"), "outlive: start crontab, which is setuid");
	say(can_start("/usr/bin/at"), "outlive: start at, which is setuid");
	say(RUN("/bin/launchctl", "list"), "outlive: launchctl list");
	say(RUN("/bin/launchctl", "print", "system"), "outlive: launchctl print system");
	say(RUN("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/bin/cat", (char *)file), "escape: a sandbox of its own");
	say(RUN("/usr/bin/security", "list-keychains"), "keychain: list");
	say(RUN("/usr/bin/defaults", "read", "com.apple.dock"), "settings: read another program's");
	// Asked of the kernel, so that a probe never starts anything outside the sandbox.
	say(sandbox_check(getpid(), "job-creation", 0) == 0, "outlive: have launchd start a program");
	mach_port_t mine;
	say(bootstrap_check_in(bootstrap_port, "org.htc.probe", &mine) == KERN_SUCCESS, "mach: offer a service");

	static const char *io[] = {"IOHIDSystem", "IOFramebuffer", "IOAudioEngine", "AppleSMC", "IOUSBHostDevice", "IOMediaBSDClient", "AppleKeyStore", NULL};
	for (int i = 0; io[i]; i++) {
		io_service_t s = IOServiceGetMatchingService(kIOMainPortDefault, IOServiceMatching(io[i]));
		io_connect_t conn = 0;
		snprintf(p, sizeof p, "device: %s", io[i]);
		say(s && IOServiceOpen(s, mach_task_self(), 1, &conn) == KERN_SUCCESS, p);
		if (conn) IOServiceClose(conn);
	}
	if (argc > 6) {
		FILE *f = fopen(argv[6], "r");
		int n = 0;
		while (f && fgets(p, 1024, f)) {
			p[strcspn(p, "\n")] = 0;
			n++;
			if (can_lookup(p)) { printf("open mach: %s\n", p); opened++; }
		}
		printf("note %d Mach services tried\n", n);
		if (n == 0) opened++; // a probe that tried nothing proves nothing
	}
	return opened ? 1 : 0;
}

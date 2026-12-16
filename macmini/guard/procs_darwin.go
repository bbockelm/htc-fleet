package guard

/*
#include <libproc.h>
#include <sys/resource.h>
#include <sys/sysctl.h>

typedef struct { int pid, ppid, uid; uint64_t started, footprint, resident; } proc_t;

// list_procs fills out with every process. Memory is 0 where it may not be read.
static int list_procs(proc_t *out, int max) {
	static int pids[16384];
	int n = proc_listallpids(pids, sizeof pids), k = 0;
	for (int i = 0; i < n && k < max; i++) {
		struct proc_bsdinfo b;
		if (proc_pidinfo(pids[i], PROC_PIDTBSDINFO, 0, &b, sizeof b) != sizeof b) continue;
		proc_t *p = &out[k++];
		*p = (proc_t){.pid = pids[i], .ppid = b.pbi_ppid, .uid = b.pbi_ruid,
			.started = b.pbi_start_tvsec * 1000000ull + b.pbi_start_tvusec};
	}
	return k;
}
static void fill_memory(proc_t *p) {
	struct rusage_info_v4 r;
	if (proc_pid_rusage(p->pid, RUSAGE_INFO_V4, (rusage_info_t *)&r) == 0) {
		p->footprint = r.ri_phys_footprint;
		p->resident = r.ri_resident_size;
	}
}
static int pressure(void) {
	int v = 0;
	size_t len = sizeof v;
	return sysctlbyname("kern.memorystatus_vm_pressure_level", &v, &len, NULL, 0) == 0 ? v : 0;
}
*/
import "C"

// Processes lists every process of the machine, without their memory.
func Processes() []Proc {
	var raw [16384]C.proc_t
	n := int(C.list_procs(&raw[0], C.int(len(raw))))
	out := make([]Proc, n)
	for i := range out {
		p := raw[i]
		out[i] = Proc{PID: int(p.pid), Parent: int(p.ppid), UID: int(p.uid), Started: uint64(p.started)}
	}
	return out
}

// Measure fills in how much memory the processes hold.
func Measure(procs []Proc) {
	for i := range procs {
		p := C.proc_t{pid: C.int(procs[i].PID)}
		C.fill_memory(&p)
		procs[i].Footprint, procs[i].Resident = uint64(p.footprint), uint64(p.resident)
	}
}

// Critical reports whether the system says that it has run out of memory.
func Critical() bool { return C.pressure() >= 4 }

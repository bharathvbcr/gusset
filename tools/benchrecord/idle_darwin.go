//go:build darwin && cgo

package main

/*
#include <mach/mach.h>
#include <mach/mach_host.h>
#include <mach/host_info.h>

static int gusset_darwin_cpu_ticks(uint64_t *idle_out, uint64_t *total_out) {
	host_cpu_load_info_data_t info;
	mach_msg_type_number_t count = HOST_CPU_LOAD_INFO_COUNT;
	kern_return_t kr = host_statistics(
		mach_host_self(),
		HOST_CPU_LOAD_INFO,
		(host_info_t)&info,
		&count
	);
	if (kr != KERN_SUCCESS) {
		return (int)kr;
	}
	uint64_t user = info.cpu_ticks[CPU_STATE_USER];
	uint64_t sys  = info.cpu_ticks[CPU_STATE_SYSTEM];
	uint64_t idle = info.cpu_ticks[CPU_STATE_IDLE];
	uint64_t nice = info.cpu_ticks[CPU_STATE_NICE];
	*idle_out = idle;
	*total_out = user + sys + idle + nice;
	return 0;
}
*/
import "C"
import (
	"fmt"
	"time"
)

func readCPUIdle() (float64, error) {
	var idle1, total1 C.uint64_t
	if kr := C.gusset_darwin_cpu_ticks(&idle1, &total1); kr != 0 {
		return 0, fmt.Errorf("host_statistics(HOST_CPU_LOAD_INFO) failed: kern_return=%d", int(kr))
	}
	time.Sleep(500 * time.Millisecond)
	var idle2, total2 C.uint64_t
	if kr := C.gusset_darwin_cpu_ticks(&idle2, &total2); kr != 0 {
		return 0, fmt.Errorf("host_statistics(HOST_CPU_LOAD_INFO) failed: kern_return=%d", int(kr))
	}
	totalDelta := uint64(total2) - uint64(total1)
	if totalDelta == 0 {
		return 0, fmt.Errorf("zero CPU ticks elapsed in host_statistics")
	}
	idleDelta := uint64(idle2) - uint64(idle1)
	return (float64(idleDelta) / float64(totalDelta)) * 100.0, nil
}

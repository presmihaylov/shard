//go:build darwin && cgo

package vz

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
#include <IOKit/IOKitLib.h>
#include <CoreFoundation/CoreFoundation.h>

// consoleLocked is 1 when the session on the console has its screen locked, 0 when it does not, and -1 when no session is on it.
static int consoleLocked(void) {
	io_registry_entry_t root = IORegistryGetRootEntry(MACH_PORT_NULL);
	if (root == MACH_PORT_NULL) {
		return -1;
	}
	CFTypeRef users = IORegistryEntryCreateCFProperty(root, CFSTR("IOConsoleUsers"), kCFAllocatorDefault, 0);
	IOObjectRelease(root);
	if (users == NULL) {
		return -1;
	}
	int answer = -1;
	if (CFGetTypeID(users) == CFArrayGetTypeID()) {
		for (CFIndex i = 0; i < CFArrayGetCount((CFArrayRef)users); i++) {
			CFTypeRef user = CFArrayGetValueAtIndex((CFArrayRef)users, i);
			if (CFGetTypeID(user) != CFDictionaryGetTypeID()) {
				continue;
			}
			if (CFDictionaryGetValue((CFDictionaryRef)user, CFSTR("kCGSSessionOnConsoleKey")) != kCFBooleanTrue) {
				continue;
			}
			answer = CFDictionaryGetValue((CFDictionaryRef)user, CFSTR("CGSSessionScreenIsLocked")) == kCFBooleanTrue ? 1 : 0;
		}
	}
	CFRelease(users);

	return answer;
}
*/
import "C"

// ScreenLocked reads the console session from the IORegistry, as ioreg does; known is false when no session is on the console.
func ScreenLocked() (locked, known bool) {
	switch C.consoleLocked() {
	case 1:
		return true, true
	case 0:
		return false, true
	}

	return false, false
}

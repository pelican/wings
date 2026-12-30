/*
 * Lets programs that use Mono run when Docker emulates Intel processors on ARM.
 *
 * Mono asks for memory below 2 GB (MAP_32BIT) for the code it generates, because that code can
 * only jump 2 GB far. ARM kernels ignore that flag, so Mono stops when it starts with
 * "x86-codegen.h:410, condition `offset == (gint32)offset' not met". This library asks for low
 * addresses itself. Every other request is passed on unchanged.
 */
#define _GNU_SOURCE
#include <errno.h>
#include <stdint.h>
#include <sys/mman.h>
#include <sys/syscall.h>
#include <unistd.h>

#define FIRST 0x10000000UL
#define LAST 0x7fff0000UL
#define STEP 0x10000UL

static uintptr_t next = FIRST;

void *mmap(void *address, size_t length, int protection, int flags, int file, off_t offset)
{
    if ((flags & MAP_32BIT) && !(flags & (MAP_FIXED | MAP_FIXED_NOREPLACE | MAP_HUGETLB)) && length > 0) {
        size_t size = (length + STEP - 1) & ~(STEP - 1);
        uintptr_t start = __atomic_load_n(&next, __ATOMIC_RELAXED);
        uintptr_t wish = start;
        int wrapped = 0;

        /* Where the caller would like it, but only when that is low enough */
        if (address != NULL && (uintptr_t) address < LAST) {
            void *memory = (void *) syscall(SYS_mmap, address, length, protection, flags & ~MAP_32BIT, file, offset);
            if (memory == MAP_FAILED || (uintptr_t) memory + length <= LAST) {
                return memory;
            }
            syscall(SYS_munmap, memory, length);
        }

        /* Once around, so what was given back is found again */
        while (!wrapped || wish < start) {
            if (wish + size > LAST) {
                if (wrapped) {
                    break;
                }
                wrapped = 1;
                wish = FIRST;
                continue;
            }

            /* Only a wish: when something is there already, the kernel picks another place */
            void *memory = (void *) syscall(SYS_mmap, (void *) wish, length, protection, flags & ~MAP_32BIT, file, offset);
            if (memory == MAP_FAILED) {
                return memory;
            }
            if ((uintptr_t) memory + length <= LAST) {
                __atomic_store_n(&next, (uintptr_t) memory + size, __ATOMIC_RELAXED);

                return memory;
            }
            syscall(SYS_munmap, memory, length);
            wish += STEP;
        }

        /* Nothing large enough is free below 2 GB, which Linux on Intel answers the same way */
        errno = ENOMEM;

        return MAP_FAILED;
    }

    return (void *) syscall(SYS_mmap, address, length, protection, flags, file, offset);
}

void *mmap64(void *address, size_t length, int protection, int flags, int file, off_t offset)
{
    return mmap(address, length, protection, flags, file, offset);
}

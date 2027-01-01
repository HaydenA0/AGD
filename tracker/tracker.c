// Preloaded into the debugged program when "Track memory" is on. It records
// every allocation in agd_memory, which graph.py reads from the outside, and
// calls the empty functions below, on which agd sets breakpoints.

#define _GNU_SOURCE
#include <errno.h>
#include <malloc.h>
#include <pthread.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>

#define CAPACITY (1u << 18) // different addresses
#define SLOTS (CAPACITY * 2)
#define HELD_BLOCKS (1u << 15)
#define HELD_BYTES (32u << 20)
#define EXPORT __attribute__((visibility("default")))
#define CALLER __builtin_return_address(0)

// glibc's own functions. Looking them up with dlsym would itself allocate.
extern void *__libc_malloc(size_t);
extern void *__libc_calloc(size_t, size_t);
extern void *__libc_memalign(size_t, size_t);
extern void __libc_free(void *);

// The latest allocation at an address. graph.py knows this layout.
struct record {
  void *address;
  size_t size;
  void *allocated_by;
  void *freed_by; // NULL while it is in use
  size_t number;  // increases with every allocation
};

EXPORT struct {
  size_t count;
  size_t overflow; // allocations that didn't fit in the table
  struct record *records;
  void *bad_address; // the last invalid free
} agd_memory;

static uint32_t *slots; // hash table of indexes into records, plus 1
static size_t last_number;

// Freed blocks are only given back to malloc some time later. Otherwise it
// would soon reuse their addresses, and pointers to freed memory would seem to
// lead to something valid.
static void *held[HELD_BLOCKS]; // a ring, from first_held on
static size_t first_held, held_blocks, held_bytes;
static pthread_mutex_t mutex = PTHREAD_MUTEX_INITIALIZER;

EXPORT __attribute__((noinline)) void agd_bad_free(void) { __asm__ volatile(""); }
EXPORT __attribute__((noinline)) void agd_program_ends(void) { __asm__ volatile(""); }

__attribute__((constructor)) static void start(void) {
  unsetenv("LD_PRELOAD"); // programs that this one runs aren't tracked
}

__attribute__((destructor)) static void end(void) { agd_program_ends(); }

static void *map(size_t size) {
  void *memory = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS | MAP_NORESERVE, -1, 0);
  return memory == MAP_FAILED ? NULL : memory;
}

// Returns the slot of the address, or the empty one where it belongs.
static uint32_t *find_slot(void *address) {
  if (slots == NULL) {
    agd_memory.records = map(CAPACITY * sizeof(struct record));
    slots = map(SLOTS * sizeof(uint32_t));
    if (agd_memory.records == NULL || slots == NULL) _exit(127);
  }
  size_t i = ((uintptr_t)address >> 4) * 0x9E3779B97F4A7C15u >> 45;
  while (slots[i] != 0 && agd_memory.records[slots[i] - 1].address != address) i = (i + 1) % SLOTS;
  return &slots[i];
}

static struct record *find(void *address) {
  uint32_t slot = *find_slot(address);
  return slot == 0 ? NULL : &agd_memory.records[slot - 1];
}

static void add(void *address, size_t size, void *caller) {
  uint32_t *slot = find_slot(address);
  if (*slot == 0) {
    if (agd_memory.count == CAPACITY) {
      agd_memory.overflow++;
      return;
    }
    agd_memory.records[agd_memory.count].address = address;
    *slot = ++agd_memory.count;
  }
  struct record *record = &agd_memory.records[*slot - 1];
  record->size = size;
  record->allocated_by = caller;
  record->freed_by = NULL;
  record->number = ++last_number;
}

static int is_bad(struct record *record) {
  return record == NULL ? agd_memory.overflow == 0 : record->freed_by != NULL;
}

// agd stops here. After that the program aborts, as it does without agd if
// glibc notices the mistake.
__attribute__((noreturn)) static void report_bad(void *address) {
  agd_memory.bad_address = address;
  pthread_mutex_unlock(&mutex);
  agd_bad_free();
  abort();
}

// The lock is held during the real call too. Otherwise another thread could
// get a freed address before it is recorded as freed.

static void release(void *address) {
  size_t size = malloc_usable_size(address);
  if (size > HELD_BYTES / 4) {
    __libc_free(address);
    return;
  }
  while (held_blocks == HELD_BLOCKS || (held_blocks > 0 && held_bytes + size > HELD_BYTES)) {
    void *oldest = held[first_held];
    first_held = (first_held + 1) % HELD_BLOCKS;
    held_blocks--;
    held_bytes -= malloc_usable_size(oldest);
    __libc_free(oldest);
  }
  held[(first_held + held_blocks) % HELD_BLOCKS] = address;
  held_blocks++;
  held_bytes += size;
}

static void *allocate(size_t alignment, size_t size, void *caller) {
  pthread_mutex_lock(&mutex);
  void *address = alignment == 0 ? __libc_malloc(size) : __libc_memalign(alignment, size);
  if (address != NULL) add(address, size, caller);
  pthread_mutex_unlock(&mutex);
  return address;
}

EXPORT void *malloc(size_t size) { return allocate(0, size, CALLER); }

EXPORT void *calloc(size_t count, size_t size) {
  pthread_mutex_lock(&mutex);
  void *address = __libc_calloc(count, size);
  if (address != NULL) add(address, count * size, CALLER);
  pthread_mutex_unlock(&mutex);
  return address;
}

EXPORT void free(void *address) {
  if (address == NULL) return;
  pthread_mutex_lock(&mutex);
  struct record *record = find(address);
  if (is_bad(record)) report_bad(address);
  if (record != NULL) record->freed_by = CALLER;
  release(address);
  pthread_mutex_unlock(&mutex);
}

static void *resize(void *old, size_t size, void *caller) {
  if (old == NULL) return allocate(0, size, caller);
  pthread_mutex_lock(&mutex);
  struct record *record = find(old);
  if (is_bad(record)) report_bad(old);
  void *address = NULL;
  if (size > 0 && size <= malloc_usable_size(old)) {
    address = old;
    if (record != NULL) record->size = size;
  } else {
    if (size > 0) address = __libc_malloc(size);
    if (address != NULL) {
      // It grows, so all of the old block fits.
      memcpy(address, old, record != NULL ? record->size : malloc_usable_size(old));
      add(address, size, caller);
    }
    if (address != NULL || size == 0) {
      if (record != NULL) record->freed_by = caller;
      release(old);
    }
  }
  pthread_mutex_unlock(&mutex);
  return address;
}

EXPORT void *realloc(void *old, size_t size) { return resize(old, size, CALLER); }

EXPORT void *reallocarray(void *old, size_t count, size_t size) {
  size_t total;
  if (__builtin_mul_overflow(count, size, &total)) {
    errno = ENOMEM;
    return NULL;
  }
  return resize(old, total, CALLER);
}

EXPORT void *memalign(size_t alignment, size_t size) { return allocate(alignment, size, CALLER); }
EXPORT void *aligned_alloc(size_t alignment, size_t size) { return allocate(alignment, size, CALLER); }
EXPORT void *valloc(size_t size) { return allocate(getpagesize(), size, CALLER); }

EXPORT int posix_memalign(void **result, size_t alignment, size_t size) {
  if (alignment % sizeof(void *) != 0 || alignment == 0 || (alignment & (alignment - 1)) != 0) return EINVAL;
  void *address = allocate(alignment, size, CALLER);
  if (address == NULL) return ENOMEM;
  *result = address;
  return 0;
}

// glibc's versions call malloc themselves, which would hide the real caller.

static char *copy(const char *text, size_t length, void *caller) {
  char *result = allocate(0, length + 1, caller);
  if (result == NULL) return NULL;
  memcpy(result, text, length);
  result[length] = '\0';
  return result;
}

#undef strdup
#undef strndup
EXPORT char *strdup(const char *text) { return copy(text, strlen(text), CALLER); }
EXPORT char *strndup(const char *text, size_t size) { return copy(text, strnlen(text, size), CALLER); }

// The first part of allocations.c and waits.c: a table of call stacks. agd reads
// it from the outside when the program exits.

#define _GNU_SOURCE
#include <errno.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unwind.h>

#define CALLERS (1u << 17) // different return addresses, a power of 2
#define STACKS (1u << 20)  // different stacks, a power of 2
#define POOL (1u << 26)    // callers in all stacks
#define DEPTH 1024         // different callers in one stack
#define EXPORT __attribute__((visibility("default")))
#define THREAD static __thread __attribute__((tls_model("initial-exec")))

extern void *__libc_malloc(size_t);
extern void *__libc_calloc(size_t, size_t);
extern void *__libc_realloc(void *, size_t);
extern void *__libc_memalign(size_t, size_t);

// A return address, and how far its function's caller is up the stack. That is
// the same every time, except in a few functions. Knowing it makes walking the
// stack about as fast as with frame pointers.
struct caller {
  uintptr_t address;
  int64_t size; // or one of these:
};
enum { UNKNOWN = 0, OUTERMOST = -1, VARIES = -2 };

// agd knows this layout.
struct stack {
  uint64_t hash; // 0 if this entry is not used
  uint64_t first, depth; // in the pool
  uint64_t count, grown, bytes; // only for allocations.c
};

EXPORT struct {
  struct caller *callers;
  struct stack *stacks;
  uint32_t *pool; // indexes of callers
  uint64_t used;  // of the pool
  uint64_t lost;  // stacks that didn't fit
  uint64_t ready;
} agd_stacks;
#define all agd_stacks

// The stack that is being walked. A caller that is there several times, in a
// recursion, is only kept once. Otherwise every depth would be a new stack.
THREAD uint32_t found[DEPTH];
THREAD uint32_t depth;
THREAD uint64_t seen[CALLERS / 64];
THREAD int busy, full;

__attribute__((constructor)) static void start(void) {
  // Programs that this one runs aren't counted.
  char *preload = getenv("LD_PRELOAD");
  char *others = preload == NULL ? NULL : strchr(preload, ':');
  if (others != NULL) setenv("LD_PRELOAD", others + 1, 1);
  else unsetenv("LD_PRELOAD");
}

static void *map(size_t size) {
  void *memory = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS | MAP_NORESERVE, -1, 0);
  return memory == MAP_FAILED ? NULL : memory;
}

static int prepare(void) {
  uint64_t state = __atomic_load_n(&all.ready, __ATOMIC_ACQUIRE);
  if (state == 2) return 1;
  // The first allocation comes before there are threads.
  if (state == 1 || __atomic_exchange_n(&all.ready, 1, __ATOMIC_ACQ_REL) != 0) return 0;
  all.callers = map(CALLERS * sizeof *all.callers);
  all.stacks = map(STACKS * sizeof *all.stacks);
  all.pool = map(POOL * sizeof *all.pool);
  if (all.callers == NULL || all.stacks == NULL || all.pool == NULL) return 0;
  __atomic_store_n(&all.ready, 2, __ATOMIC_RELEASE);
  return 1;
}

static struct caller *find(uintptr_t address, int add) {
  size_t i = address * 0x9E3779B97F4A7C15u >> 47;
  for (int tries = 0; tries < 256; tries++, i = (i + 1) % CALLERS) {
    struct caller *c = &all.callers[i];
    uintptr_t here = __atomic_load_n(&c->address, __ATOMIC_ACQUIRE);
    if (here == address) return c;
    if (here != 0) continue;
    if (!add) return NULL;
    if (__atomic_compare_exchange_n(&c->address, &here, address, 0, __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE) || here == address) return c;
  }
  return NULL;
}

static void forget(void) {
  for (uint32_t i = 0; i < depth; i++) seen[found[i] / 64] = 0;
  depth = 0;
  full = 0;
}

static void keep(struct caller *c) {
  uint32_t i = c - all.callers;
  if (seen[i / 64] >> i % 64 & 1) return;
  if (depth == DEPTH) {
    full = 1;
    return;
  }
  seen[i / 64] |= 1ull << i % 64;
  found[depth++] = i;
}

static void learn(struct caller *c, int64_t size) {
  int64_t old = UNKNOWN;
  if (!__atomic_compare_exchange_n(&c->size, &old, size, 0, __ATOMIC_RELAXED, __ATOMIC_RELAXED) && old != size)
    __atomic_store_n(&c->size, VARIES, __ATOMIC_RELAXED);
}

// Walks with the sizes that are known. It returns 0 if it can't go on.
static int walk_fast(uintptr_t address, uintptr_t stack) {
  for (;;) {
    struct caller *c = find(address, 0);
    if (c == NULL) return 0;
    int64_t size = __atomic_load_n(&c->size, __ATOMIC_RELAXED);
    if (size == UNKNOWN || size == VARIES) return 0;
    keep(c);
    if (size == OUTERMOST) return 1;
    stack += size;
    address = ((uintptr_t *)stack)[-1];
  }
}

struct walk {
  uintptr_t address, stack; // where to begin
  struct caller *last;
  uintptr_t last_stack;
};

static _Unwind_Reason_Code visit(struct _Unwind_Context *context, void *data) {
  struct walk *w = data;
  uintptr_t address = _Unwind_GetIP(context), stack = _Unwind_GetCFA(context);
  if (w->last == NULL && (address != w->address || stack != w->stack)) return _URC_NO_REASON; // still in this file
  if (address == 0) return _URC_NO_REASON;
  struct caller *c = find(address, 1);
  if (c == NULL) {
    full = 1;
    return _URC_END_OF_STACK;
  }
  if (w->last != NULL) {
    int64_t size = stack - w->last_stack;
    // In a signal handler the next address is not on the stack.
    learn(w->last, size > 0 && ((uintptr_t *)stack)[-1] == address ? size : VARIES);
  }
  keep(c);
  w->last = c;
  w->last_stack = stack;
  return _URC_NO_REASON;
}

// Returns the entry for the stack from a return address up, or NULL if there is
// no space. busy has to be set, because the unwinder may allocate.
static struct stack *find_stack(uintptr_t address, uintptr_t stack) {
  if (!walk_fast(address, stack)) {
    forget();
    struct walk w = {address, stack, NULL, 0};
    _Unwind_Backtrace(visit, &w);
    if (w.last != NULL && !full) learn(w.last, OUTERMOST);
  }
  uint64_t hash = depth;
  for (uint32_t i = 0; i < depth; i++) hash = (hash ^ found[i]) * 0x9E3779B97F4A7C15u, hash ^= hash >> 32;
  hash |= 1;
  struct stack *s = NULL;
  size_t at = hash >> 44;
  for (int tries = 0; tries < 256 && depth > 0 && !full; tries++, at = (at + 1) % STACKS) {
    uint64_t here = __atomic_load_n(&all.stacks[at].hash, __ATOMIC_ACQUIRE);
    if (here == 0 && __atomic_compare_exchange_n(&all.stacks[at].hash, &here, hash, 0, __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE)) {
      s = &all.stacks[at];
      uint64_t first = __atomic_fetch_add(&all.used, depth, __ATOMIC_RELAXED);
      if (first + depth <= POOL) {
        memcpy(all.pool + first, found, depth * sizeof *found);
        s->first = first;
        s->depth = depth;
      } // or agd sees that the depth is 0
      break;
    }
    if (here == hash) {
      s = &all.stacks[at];
      break;
    }
  }
  if (s == NULL) __atomic_fetch_add(&all.lost, 1, __ATOMIC_RELAXED);
  forget();
  return s;
}

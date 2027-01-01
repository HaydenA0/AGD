
// Preloaded into a program to measure how long its threads wait for each other
// when it is profiled. It writes down when a thread begins and ends to wait, and
// when another one lets it go on, each with its call stack. Only threads that
// have to wait take longer for it: a lock that is free costs nothing more.

#include <dlfcn.h>
#include <linux/futex.h>
#include <pthread.h>
#include <semaphore.h>
#include <stdarg.h>
#include <sys/syscall.h>
#include <time.h>
#include <unistd.h>

#define EVENTS (1u << 22)
#define SLOTS (1u << 12)

// agd knows this layout.
struct event {
  uint64_t start, end; // in ns; end is 0 if it still waited when the program ended
  uint64_t address;    // what it waited for
  uint32_t stack;      // its index
  uint32_t thread_kind; // the kind in the lowest 8 bits
};
enum { NONE, WAKE, FUTEX, MUTEX, CONDITION, JOIN, SLEEP, RWLOCK, OTHER };

EXPORT struct {
  struct event *events;
  uint64_t used, began;
} agd_waits;

// How many threads wait, by a hash of the address. Nobody has to know about the
// release of a lock that nobody waits for.
static uint32_t waiting[SLOTS];
static uint32_t threads;
THREAD uint32_t thread;
THREAD struct event *unused; // one that turned out to be no wait

static uint32_t *slot(uintptr_t address) { return &waiting[address * 0x9E3779B97F4A7C15u >> 52]; }

static uint64_t now(void) {
  struct timespec t;
  clock_gettime(CLOCK_MONOTONIC, &t);
  return t.tv_sec * 1000000000ull + t.tv_nsec;
}

__attribute__((constructor)) static void start_waits(void) {
  prepare();
  agd_waits.events = map(EVENTS * sizeof *agd_waits.events);
  agd_waits.began = now();
}

static struct event *record(int kind, uintptr_t address, uintptr_t caller, uintptr_t stack) {
  if (busy || agd_waits.events == NULL || !prepare()) return NULL;
  busy = 1;
  struct event *e = NULL;
  struct stack *s = find_stack(caller, stack);
  if (s != NULL) {
    e = unused;
    unused = NULL;
    if (e == NULL) {
      uint64_t i = __atomic_fetch_add(&agd_waits.used, 1, __ATOMIC_RELAXED);
      if (i < EVENTS) e = &agd_waits.events[i];
    }
    if (e != NULL) {
      e->end = 0;
      if (thread == 0) thread = __atomic_add_fetch(&threads, 1, __ATOMIC_RELAXED);
      e->address = address;
      e->stack = s - all.stacks;
      e->start = now();
      __atomic_store_n(&e->thread_kind, thread << 8 | kind, __ATOMIC_RELEASE);
    }
  }
  busy = 0;
  return e;
}

static void wake(uintptr_t address, uintptr_t caller, uintptr_t stack) {
  // The thread that waits has counted itself before it looked at the lock.
  if (__atomic_load_n(slot(address), __ATOMIC_SEQ_CST) == 0) return;
  int error = errno;
  record(WAKE, address, caller, stack);
  errno = error;
}

static struct event *begin(int kind, uintptr_t address, uintptr_t caller, uintptr_t stack) {
  struct event *e = record(kind, address, caller, stack);
  __atomic_fetch_add(slot(address), 1, __ATOMIC_SEQ_CST);
  return e;
}

static void end(struct event *e, uintptr_t address) {
  __atomic_fetch_sub(slot(address), 1, __ATOMIC_SEQ_CST);
  if (e != NULL) e->end = now();
}

#define HERE (uintptr_t)__builtin_return_address(0), (uintptr_t)__builtin_dwarf_cfa()

// The function that this one stands in for.
#define REAL(name) ({ \
  static typeof(&name) real; \
  typeof(&name) f = __atomic_load_n(&real, __ATOMIC_RELAXED); \
  if (f == NULL) { \
    f = (typeof(&name))dlsym(RTLD_NEXT, #name); \
    __atomic_store_n(&real, f, __ATOMIC_RELAXED); \
  } \
  f; \
})
// There is an older function with the same name, which dlsym can return.
#define REAL_CONDITION(name) ({ \
  static typeof(&name) real; \
  typeof(&name) f = __atomic_load_n(&real, __ATOMIC_RELAXED); \
  if (f == NULL) { \
    f = (typeof(&name))dlvsym(RTLD_NEXT, #name, "GLIBC_2.3.2"); \
    if (f == NULL) f = (typeof(&name))dlsym(RTLD_NEXT, #name); \
    __atomic_store_n(&real, f, __ATOMIC_RELAXED); \
  } \
  f; \
})

#define WAIT(kind, address, call) ({ \
  struct event *e = begin(kind, (uintptr_t)(address), HERE); \
  typeof(call) result = call; \
  int error = errno; \
  end(e, (uintptr_t)(address)); \
  errno = error; \
  result; \
})

// Rust's standard library uses the kernel's futex for its locks, channels and
// for parking threads. It calls it with this function.
EXPORT long syscall(long number, ...) {
  va_list list;
  va_start(list, number);
  long a[6];
  for (int i = 0; i < 6; i++) a[i] = va_arg(list, long);
  va_end(list);
  if (number == SYS_futex) {
    switch (a[1] & FUTEX_CMD_MASK) {
    case FUTEX_WAIT:
    case FUTEX_WAIT_BITSET: {
      struct event *e = begin(FUTEX, a[0], HERE);
      long result = REAL(syscall)(number, a[0], a[1], a[2], a[3], a[4], a[5]);
      int error = errno;
      end(e, a[0]);
      // It was released in the meantime, so the thread didn't wait.
      if (e != NULL && result == -1 && error == EAGAIN) {
        __atomic_store_n(&e->thread_kind, NONE, __ATOMIC_RELEASE);
        unused = e;
      }
      errno = error;
      return result;
    }
    case FUTEX_WAKE:
    case FUTEX_WAKE_BITSET:
    case FUTEX_WAKE_OP:
    case FUTEX_REQUEUE:
    case FUTEX_CMP_REQUEUE:
      wake(a[0], HERE);
    }
  }
  return REAL(syscall)(number, a[0], a[1], a[2], a[3], a[4], a[5]);
}

EXPORT int pthread_mutex_lock(pthread_mutex_t *m) {
  int result = REAL(pthread_mutex_trylock)(m);
  return result != EBUSY ? result : WAIT(MUTEX, m, REAL(pthread_mutex_lock)(m));
}

EXPORT int pthread_mutex_unlock(pthread_mutex_t *m) {
  wake((uintptr_t)m, HERE);
  return REAL(pthread_mutex_unlock)(m);
}

EXPORT int pthread_rwlock_rdlock(pthread_rwlock_t *l) {
  int result = REAL(pthread_rwlock_tryrdlock)(l);
  return result != EBUSY ? result : WAIT(RWLOCK, l, REAL(pthread_rwlock_rdlock)(l));
}

EXPORT int pthread_rwlock_wrlock(pthread_rwlock_t *l) {
  int result = REAL(pthread_rwlock_trywrlock)(l);
  return result != EBUSY ? result : WAIT(RWLOCK, l, REAL(pthread_rwlock_wrlock)(l));
}

EXPORT int pthread_rwlock_unlock(pthread_rwlock_t *l) {
  wake((uintptr_t)l, HERE);
  return REAL(pthread_rwlock_unlock)(l);
}

// Waiting for a condition also releases its lock.
EXPORT int pthread_cond_wait(pthread_cond_t *c, pthread_mutex_t *m) {
  wake((uintptr_t)m, HERE);
  return WAIT(CONDITION, c, REAL_CONDITION(pthread_cond_wait)(c, m));
}

EXPORT int pthread_cond_timedwait(pthread_cond_t *c, pthread_mutex_t *m, const struct timespec *t) {
  wake((uintptr_t)m, HERE);
  return WAIT(CONDITION, c, REAL_CONDITION(pthread_cond_timedwait)(c, m, t));
}

EXPORT int pthread_cond_clockwait(pthread_cond_t *c, pthread_mutex_t *m, clockid_t clock, const struct timespec *t) {
  wake((uintptr_t)m, HERE);
  return WAIT(CONDITION, c, REAL(pthread_cond_clockwait)(c, m, clock, t));
}

EXPORT int pthread_cond_signal(pthread_cond_t *c) {
  wake((uintptr_t)c, HERE);
  return REAL_CONDITION(pthread_cond_signal)(c);
}

EXPORT int pthread_cond_broadcast(pthread_cond_t *c) {
  wake((uintptr_t)c, HERE);
  return REAL_CONDITION(pthread_cond_broadcast)(c);
}

EXPORT int pthread_join(pthread_t t, void **value) { return WAIT(JOIN, t, REAL(pthread_join)(t, value)); }

EXPORT int pthread_barrier_wait(pthread_barrier_t *b) { return WAIT(OTHER, b, REAL(pthread_barrier_wait)(b)); }

EXPORT int sem_wait(sem_t *s) {
  if (REAL(sem_trywait)(s) == 0) return 0;
  return WAIT(CONDITION, s, REAL(sem_wait)(s));
}

EXPORT int sem_post(sem_t *s) {
  wake((uintptr_t)s, HERE);
  return REAL(sem_post)(s);
}

EXPORT int nanosleep(const struct timespec *t, struct timespec *rest) { return WAIT(SLEEP, 0, REAL(nanosleep)(t, rest)); }

EXPORT int clock_nanosleep(clockid_t clock, int flags, const struct timespec *t, struct timespec *rest) {
  return WAIT(SLEEP, 0, REAL(clock_nanosleep)(clock, flags, t, rest));
}

EXPORT unsigned sleep(unsigned seconds) { return WAIT(SLEEP, 0, REAL(sleep)(seconds)); }

EXPORT int usleep(useconds_t us) { return WAIT(SLEEP, 0, REAL(usleep)(us)); }

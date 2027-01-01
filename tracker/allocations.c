
// Preloaded into a program to count its allocations when it is profiled. For
// every call stack that allocates it counts how often, and how many bytes.

static void count(size_t bytes, int grown, uintptr_t address, uintptr_t stack) {
  if (busy || !prepare()) return;
  busy = 1;
  struct stack *s = find_stack(address, stack);
  if (s != NULL) {
    __atomic_fetch_add(&s->count, 1, __ATOMIC_RELAXED);
    __atomic_fetch_add(&s->bytes, bytes, __ATOMIC_RELAXED);
    if (grown) __atomic_fetch_add(&s->grown, 1, __ATOMIC_RELAXED);
  }
  busy = 0;
}

#define COUNT(bytes, grown) count(bytes, grown, (uintptr_t)__builtin_return_address(0), (uintptr_t)__builtin_dwarf_cfa())

EXPORT void *malloc(size_t size) {
  COUNT(size, 0);
  return __libc_malloc(size);
}

EXPORT void *calloc(size_t n, size_t size) {
  COUNT(n * size, 0);
  return __libc_calloc(n, size);
}

EXPORT void *realloc(void *old, size_t size) {
  if (size > 0) COUNT(size, old != NULL);
  return __libc_realloc(old, size);
}

EXPORT void *reallocarray(void *old, size_t n, size_t size) {
  size_t total;
  if (__builtin_mul_overflow(n, size, &total)) {
    errno = ENOMEM;
    return NULL;
  }
  if (total > 0) COUNT(total, old != NULL);
  return __libc_realloc(old, total);
}

EXPORT void *memalign(size_t alignment, size_t size) {
  COUNT(size, 0);
  return __libc_memalign(alignment, size);
}

EXPORT void *aligned_alloc(size_t alignment, size_t size) {
  COUNT(size, 0);
  return __libc_memalign(alignment, size);
}

EXPORT int posix_memalign(void **result, size_t alignment, size_t size) {
  if (alignment % sizeof(void *) != 0 || alignment == 0 || (alignment & (alignment - 1)) != 0) return EINVAL;
  COUNT(size, 0);
  void *address = __libc_memalign(alignment, size);
  if (address == NULL) return ENOMEM;
  *result = address;
  return 0;
}

// Preloaded into a server in the TCP mode. agd listens on the port that the
// server asks for, so that every client goes through agd, and the server gets
// another port. The server itself is told that it has the one it asked for.

#define _GNU_SOURCE
#include <arpa/inet.h>
#include <dlfcn.h>
#include <errno.h>
#include <netinet/in.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

#define EXPORT __attribute__((visibility("default")))
#define MOST 256

// The ports that were replaced. An entry is complete once used includes it.
static struct { uint16_t given, wanted; } ports[MOST];
static unsigned used;
static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;

static uint16_t *port_of(struct sockaddr *address) {
  if (address->sa_family == AF_INET) return &((struct sockaddr_in *)address)->sin_port;
  return &((struct sockaddr_in6 *)address)->sin6_port;
}

// Returns a connection to agd, or -1.
static int call_agd(void) {
  const char *path = getenv("AGD_PORTS");
  struct sockaddr_un address = {.sun_family = AF_UNIX};
  if (path == NULL || strlen(path) >= sizeof address.sun_path) return -1;
  strcpy(address.sun_path, path);
  int agd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
  if (agd >= 0 && connect(agd, (struct sockaddr *)&address, sizeof address) != 0) {
    close(agd);
    return -1;
  }
  return agd;
}

// Sends a line and reads the answer, which is one too.
static int ask(int agd, char *line, size_t size) {
  if (send(agd, line, strlen(line), MSG_NOSIGNAL) < 0) return 0;
  size_t n = 0;
  while (n < size - 1) {
    ssize_t got = read(agd, line + n, 1);
    if (got < 0 && errno == EINTR) continue;
    if (got <= 0) return 0;
    if (line[n++] == '\n') break;
  }
  line[n] = 0;
  return 1;
}

static int option(int fd, int level, int name) {
  int value = 0;
  socklen_t size = sizeof value;
  return getsockopt(fd, level, name, &value, &size) == 0 ? value : 0;
}

EXPORT int bind(int fd, const struct sockaddr *address, socklen_t length) {
  int (*real)(int, const struct sockaddr *, socklen_t) = dlsym(RTLD_NEXT, "bind");
  int (*name)(int, struct sockaddr *, socklen_t *) = dlsym(RTLD_NEXT, "getsockname");
  int before = errno;
  if (address == NULL || !(address->sa_family == AF_INET && length >= sizeof(struct sockaddr_in) ||
                           address->sa_family == AF_INET6 && length >= sizeof(struct sockaddr_in6)) ||
      length > sizeof(struct sockaddr_storage) ||
      option(fd, SOL_SOCKET, SO_TYPE) != SOCK_STREAM || option(fd, SOL_SOCKET, SO_REUSEPORT))
    return real(fd, address, length);
  int agd = call_agd();
  if (agd < 0) {
    errno = before;
    return real(fd, address, length);
  }

  struct sockaddr_storage copy;
  memcpy(&copy, address, length);
  uint16_t *port = port_of((struct sockaddr *)&copy);
  int is6 = address->sa_family == AF_INET6;
  char ip[INET6_ADDRSTRLEN], line[128];
  inet_ntop(address->sa_family, is6 ? (void *)&((struct sockaddr_in6 *)&copy)->sin6_addr : (void *)&((struct sockaddr_in *)&copy)->sin_addr, ip, sizeof ip);
  snprintf(line, sizeof line, "%s %d %d\n", ip, ntohs(*port), is6 && option(fd, IPPROTO_IPV6, IPV6_V6ONLY));
  int error, wanted;
  if (!ask(agd, line, sizeof line) || sscanf(line, "%d %d", &error, &wanted) != 2) {
    close(agd);
    errno = before;
    return real(fd, address, length);
  }
  if (error == 0) {
    *port = 0;
    socklen_t size = sizeof copy;
    if (real(fd, (struct sockaddr *)&copy, length) != 0 || name(fd, (struct sockaddr *)&copy, &size) != 0) error = errno;
  }
  if (error == 0) {
    pthread_mutex_lock(&lock);
    if (used < MOST) {
      ports[used].given = *port;
      ports[used].wanted = htons(wanted);
      __atomic_store_n(&used, used + 1, __ATOMIC_RELEASE);
    }
    pthread_mutex_unlock(&lock);
    snprintf(line, sizeof line, "%d\n", ntohs(*port));
    ask(agd, line, sizeof line);
  }
  close(agd);
  errno = error ? error : before;
  return error ? -1 : 0;
}

EXPORT int getsockname(int fd, struct sockaddr *restrict address, socklen_t *restrict length) {
  int (*real)(int, struct sockaddr *, socklen_t *) = dlsym(RTLD_NEXT, "getsockname");
  int result = real(fd, address, length);
  if (result != 0 || *length < sizeof(struct sockaddr_in) || (address->sa_family != AF_INET && address->sa_family != AF_INET6)) return result;
  uint16_t *port = port_of(address);
  for (unsigned i = __atomic_load_n(&used, __ATOMIC_ACQUIRE); i-- > 0;)
    if (ports[i].given == *port) {
      *port = ports[i].wanted;
      break;
    }
  return result;
}

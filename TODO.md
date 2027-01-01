# TODO

Ideas for debugging C programs, in the order I would build them. On hold for
now.

## Small

- [ ] **Program arguments:** a field next to the program path. Programs can't get
      any arguments yet.
- [ ] **Remember breakpoints and the program path** when agd restarts. They are in
      `sessionStorage`, and the port changes on every start, so they get lost.

## Memory errors

- [ ] **Guard bytes in Track memory:** add a few bytes after each block, and check
      them at every stop and every `free`. Mark a damaged block red in the memory
      map.
  - No recompiling needed.
  - Only shows that the overflow happened since the last stop, not the line.
  - Only catches writes on the heap, not reads and not the stack.
- [ ] **AddressSanitizer:** for programs compiled with `-fsanitize=address`, stop on
      the line of the bad read or write, and show the block in the memory map.
  - Catches overflows on the heap and the stack, and use after free.
  - Replaces `malloc`, so Track memory can't run at the same time.

## Stopping at the right moment

- [ ] **Watchpoints:** stop when a chosen variable or byte changes. Set one with a
      right-click on a field in the memory map. x86 allows four at a time.
- [ ] **Conditional breakpoints:** stop only when, for example, `i == 4000`.

## Memory map

- [ ] **Color by type or by allocating line,** to see which code uses the most memory.
- [ ] **Leaks:** stop just before the program exits and mark what was never freed.
- [ ] **Faster loading:** with 50,000 blocks, the map takes about half a second to
      load after each step.

## To investigate

- [ ] `TestSkipIgnoresBreakpoints` hung once while the program was continuing. It
      then passed more than 300 repeat runs. The cause is unknown.

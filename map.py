# Appended to graph.py. agd_map() collects what the "Memory Map" view draws: the
# stack, the globals and the heap, and the types needed to label their bytes.

MAX_MAP_CALLS = 64
MAX_GLOBALS = 500
MAX_FIELDS = 300  # of one type
MAX_COMPARED = 16 << 20  # bytes that are compared with the previous stop
MAX_CHANGES = 4000

# Flags of a block
FREED, NEW, CHANGED, MALLOC_OWN = 1, 2, 4, 8

NO_ADDRESS = lldb.LLDB_INVALID_ADDRESS

map_types = {}  # (address, number of the allocation) -> type, to still know it once it is freed
map_stops = {}  # the last two stops that were drawn


class Types:
    """The types on the map. Each is described once, as its plain fields."""

    def __init__(self):
        self.indexes = {}
        self.described = []
        self.pointers = []  # per type: [[offset, pointee type, its size, its index or None]]

    def add(self, kind):
        """Returns the index of the type."""
        name = kind.GetName()
        key = (name, kind.GetByteSize())
        if key not in self.indexes:
            self.indexes[key] = len(self.described)
            fields, pointers = [], []
            self.collect(kind, 0, "", fields, pointers)
            self.described.append({"name": name, "size": kind.GetByteSize(), "fields": fields})
            self.pointers.append(pointers)
        return self.indexes[key]

    def collect(self, kind, offset, name, fields, pointers):
        """Adds [offset, size, name, kind, type name] for each plain field."""
        plain_type = kind.GetCanonicalType()
        size = plain_type.GetByteSize()
        if size == 0 or len(fields) >= MAX_FIELDS:
            return
        kind_class = plain_type.GetTypeClass()
        if kind_class == lldb.eTypeClassUnion:
            # Its members share the bytes, so none of them is the right one.
            members = [plain_type.GetFieldAtIndex(i) for i in range(plain_type.GetNumberOfFields())]
            for member in members:
                self.collect(member.GetType(), offset, "", [], pointers)
            names = " | ".join(m.GetName() or "?" for m in members)
            fields.append([offset, size, "%s (%s)" % (name, names) if name else names, "raw", kind.GetName()])
        elif is_record(plain_type):
            prefix = name + "." if name else ""
            for i in range(plain_type.GetNumberOfFields()):
                field = plain_type.GetFieldAtIndex(i)
                field_name = prefix + (field.GetName() or "")
                if not field.IsBitfield():
                    self.collect(field.GetType(), offset + field.GetOffsetInBytes(), field_name, fields, pointers)
                    continue
                first = field.GetOffsetInBits()
                start = offset + first // 8
                end = offset + (first + field.GetBitfieldSizeInBits() + 7) // 8
                field_name += ":%d" % field.GetBitfieldSizeInBits()
                last = fields[-1] if fields else None
                if last and last[3] == "raw" and last[4] == "bits" and start < last[0] + last[1]:
                    last[1] = max(last[0] + last[1], end) - last[0]
                    last[2] += ", " + field_name
                else:
                    fields.append([start, end - start, field_name, "raw", "bits"])
        elif kind_class == lldb.eTypeClassArray:
            element = plain_type.GetArrayElementType()
            count = size // max(element.GetByteSize(), 1)
            if is_char(element):
                fields.append([offset, size, name, "text", kind.GetName()])
                return
            for i in range(count):
                if len(fields) >= MAX_FIELDS:
                    break
                self.collect(element, offset + i * element.GetByteSize(), "%s[%d]" % (name, i), fields, pointers)
        else:
            flags = plain_type.GetTypeFlags()
            if flags & lldb.eTypeIsPointer:
                code = "pointer"
                pointee = plain_type.GetPointeeType()
                pointers.append([offset, pointee, pointee.GetByteSize(), None])
            elif flags & lldb.eTypeIsFloat and size in (4, 8):
                code = "float"
            elif is_char(kind):
                code = "char"
            elif size <= 8 and flags & (lldb.eTypeIsInteger | lldb.eTypeIsEnumeration) or plain_type.GetBasicType() == lldb.eBasicTypeBool:
                code = "signed" if flags & lldb.eTypeIsSigned else "unsigned"
            else:
                code = "raw"
            fields.append([offset, size, name, code, kind.GetName()])


class Map:
    def __init__(self, target, thread, options):
        self.target, self.thread = target, thread
        self.folder = os.path.join(options["folder"], "")
        self.stop = options["stop"]
        self.memory = Memory(target)
        self.types = Types()
        self.calls, self.globals = [], []
        self.places, self.place_indexes = [], {}
        self.same_pages = set()  # that didn't change since the previous stop
        self.describe = places(target, options["folder"])

    def variable(self, value, name):
        address, size = value.GetLoadAddress(), value.GetByteSize()
        if address == NO_ADDRESS or size == 0:
            return None
        return {"address": address, "size": size, "name": name, "type": self.types.add(plain(value).GetType())}

    def add_calls(self):
        """Every call reaches from where the one that it made ends up to its
        own return address. Addresses increase towards the outermost call."""
        found = []
        for i in range(MAX_MAP_CALLS):
            frame = self.thread.GetFrameAtIndex(i)
            if not frame.IsValid() or frame.GetCFA() == NO_ADDRESS:
                break
            found.append(frame)
        inside = [i for i, f in enumerate(found) if self.path(f).startswith(self.folder)]
        if not inside:
            return
        self.more_calls = len(found) == MAX_MAP_CALLS
        bottom = self.thread.GetFrameAtIndex(0).GetSP()
        for i, frame in enumerate(found[:inside[-1] + 1]):
            line = frame.GetLineEntry()
            top = frame.GetCFA()
            call = {"name": frame.GetFunctionName() or "?", "line": line.GetLine() if i in inside else 0, "variables": []}
            if i in inside:
                used = {}
                for value in frame.GetVariables(True, True, False, True):
                    name = value.GetName() or "?"
                    used[name] = used.get(name, 0) + 1
                    variable = self.variable(value, name if used[name] == 1 else "%s#%d" % (name, used[name]))
                    if variable is None:
                        continue
                    if value.GetDeclaration().GetLine() > line.GetLine():
                        variable["unset"] = True
                    call["variables"].append(variable)
            if i == 0:
                # A function that calls no other can have variables below the
                # stack pointer.
                bottom = min([bottom] + [v["address"] for v in call["variables"]]) & ~15
            if i + 1 < len(found):
                caller = found[i + 1]
                if self.memory.word(top - 8) == caller.GetPC():
                    call["variables"].append({"address": top - 8, "size": 8, "name": "return address", "type": -1,
                                              "text": "%s, line %d" % (caller.GetFunctionName(), caller.GetLineEntry().GetLine())
                                              if i + 1 in inside else "code in %s" % caller.GetModule().GetFileSpec().GetFilename()})
                    if self.memory.word(top - 16) == caller.GetFP() and not any(
                            v["address"] < top - 8 and v["address"] + v["size"] > top - 16 for v in call["variables"]):
                        call["variables"].append({"address": top - 16, "size": 8, "name": "saved frame pointer", "type": -1,
                                                  "text": "where the variables of %s are" % caller.GetFunctionName()})
            call["variables"] = [v for v in call["variables"] if bottom <= v["address"] < top]
            call["variables"].sort(key=lambda v: v["address"])
            call["start"], call["end"] = bottom, top
            self.calls.append(call)
            bottom = top

    def path(self, frame):
        return os.path.realpath(frame.GetLineEntry().GetFileSpec().fullpath or "")

    def add_globals(self):
        seen = set()
        for value in self.target.FindGlobalVariables(".*", MAX_GLOBALS, lldb.eMatchTypeRegex):
            file = os.path.realpath(value.GetDeclaration().GetFileSpec().fullpath or "")
            address = value.GetLoadAddress()
            if not file.startswith(self.folder) or address in seen or self.memory.region(address) is None:
                continue
            seen.add(address)
            variable = self.variable(value, value.GetName() or "?")
            if variable:
                self.globals.append(variable)
        self.globals.sort(key=lambda v: v["address"])

    def find_types(self):
        """Follows all pointers from the variables on. Returns what the blocks
        hold, as address -> type."""
        found = {}
        memory = self.memory
        todo = collections.deque()
        for variable in [v for c in self.calls for v in c["variables"]] + self.globals:
            if variable["type"] >= 0 and not variable.get("unset"):
                todo.append((variable["address"], variable["type"]))
        big = {}  # blocks with a region of their own
        while todo:
            address, index = todo.popleft()
            for pointer in self.types.pointers[index]:
                offset, pointee, size, inner = pointer
                target = memory.word(address + offset) if size else 0
                if not target or target in found:
                    continue
                chunk = memory.chunk(target)
                if not chunk or chunk[0] in found or (target - chunk[0]) % size:
                    continue
                start, usable, record = chunk
                if inner is None:
                    inner = pointer[3] = self.types.add(pointee)
                found[start] = inner
                known_objects.setdefault("%x" % start, (pointee, ()))
                if record:
                    map_types[start, record.number] = pointee
                    if record.freed_by:
                        continue
                elif start not in self.known_chunks:
                    big[start] = usable
                if self.types.pointers[inner]:
                    todo.extend((start + i * size, inner) for i in range(max(1, usable // size)))
        return found, big

    def place(self, address):
        if not address:
            return -1
        if address not in self.place_indexes:
            self.place_indexes[address] = len(self.places)
            self.places.append(self.describe(address))
        return self.place_indexes[address]

    def find_blocks(self):
        """Returns (address, size, flags, type, allocated at, freed at, number)
        of each block."""
        memory, records = self.memory, self.memory.records
        self.known_chunks = set(memory.chunks)
        types, big = self.find_types()
        blocks = []
        if records.found:
            for record in records.latest.values():
                index = types.get(record.address, -1)
                if index < 0 and (record.address, record.number) in map_types:
                    index = self.types.add(map_types[record.address, record.number])
                blocks.append((record.address, record.size, FREED if record.freed_by else 0, index,
                               self.place(record.allocated_by), self.place(record.freed_by), record.number))
        else:
            for address, size, free in zip(memory.chunks, memory.sizes, memory.free):
                flags = FREED if free else 0
                if address == memory.own and address not in types:
                    flags |= MALLOC_OWN
                blocks.append((address, size, flags, types.get(address, -1), -1, -1, 0))
            blocks.extend((address, size, 0, types[address], -1, -1, 0) for address, size in big.items())
        blocks.sort()
        if not records.found:
            return blocks
        # Once malloc reuses the memory of freed blocks, it belongs to others.
        result = []
        for block in blocks:
            while result and result[-1][0] + result[-1][1] > block[0]:
                if result[-1][2] & FREED and (not block[2] & FREED or result[-1][6] < block[6]):
                    result.pop()
                else:
                    break
            else:
                result.append(block)
        return result

    def group(self, blocks):
        """Returns the parts of the address space that have blocks."""
        segments, kept = [], []
        region = None
        for block in blocks:
            address, size = block[:2]
            if region is None or not region[0] <= address < region[1]:
                region = self.memory.region(address)
                if region is None:
                    continue  # given back to the system
                # malloc's own 16 bytes before a block hold its size.
                segments.append([address - 16, 0])
            segments[-1][1] = min(address + max(size, 16), region[1])
            kept.append(block)
        return segments, kept

    def compare(self, before, now, address, size, changes):
        """Adds [address, old bytes as hex] for what differs in this range."""
        def part(snapshot, start, end):
            i = bisect.bisect_right(snapshot, start, key=lambda s: s[0]) - 1
            if i < 0 or end > snapshot[i][0] + len(snapshot[i][1]):
                return None
            return snapshot[i][1][start - snapshot[i][0]:end - snapshot[i][0]]

        if all(page in self.same_pages for page in range(address >> 12, (address + size - 1 >> 12) + 1)):
            return False
        old, new = part(before, address, address + size), part(now, address, address + size)
        if old is None or new is None or old == new:
            return False
        for i in range(0, size, 64):
            if old[i:i + 64] == new[i:i + 64]:
                continue
            if len(changes) >= MAX_CHANGES:
                break
            start = None
            for j in range(i, min(i + 64, size) + 1):
                differs = j < min(i + 64, size) and old[j] != new[j]
                if differs and start is None:
                    start = j
                elif not differs and start is not None:
                    changes.append([address + start, old[start:j].hex()])
                    start = None
        return True

    def build(self):
        self.more_calls = False
        self.add_calls()
        self.add_globals()
        blocks = self.find_blocks()
        segments, blocks = self.group(blocks)

        # Comparing with the previous stop
        ranges = [(c["start"], c["end"]) for c in self.calls] + [(v["address"], v["address"] + v["size"]) for v in self.globals]
        ranges += [tuple(s) for s in segments]
        now, left = [], MAX_COMPARED
        for start, end in sorted(ranges):
            left -= end - start
            data = self.memory.read(start, end - start) if left >= 0 else None
            if data:
                now.append((start, data))
        calls = {(c["end"], c["name"]) for c in self.calls}
        if self.stop not in map_stops:
            last = max(map_stops, default=None)
            for other in [s for s in map_stops if s != last]:
                del map_stops[other]
        map_stops[self.stop] = (now, calls, {(b[0], b[6]): b[1:3] for b in blocks})
        before = map_stops[min(map_stops)] if len(map_stops) > 1 else None
        changes = []
        if before:
            old_data, old_calls, old_blocks = before
            old_starts = dict(old_data)
            for start, data in now:
                old = old_starts.get(start, b"")
                # Only whole pages, as others can have more than this range.
                for page in range(start + 4095 >> 12, start + min(len(data), len(old)) >> 12):
                    i = (page << 12) - start
                    if old[i:i + 4096] == data[i:i + 4096]:
                        self.same_pages.add(page)
            for call in self.calls:
                call["new"] = (call["end"], call["name"]) not in old_calls
                if not call["new"]:
                    for v in call["variables"]:
                        self.compare(old_data, now, v["address"], v["size"], changes)
            for v in self.globals:
                self.compare(old_data, now, v["address"], v["size"], changes)
            for i, block in enumerate(blocks):
                address, size, flags = block[:3]
                old = old_blocks.get((address, block[6]))
                if old is None or (old[1] & FREED and not flags & FREED):
                    flags |= NEW if not flags & FREED else 0
                elif self.compare(old_data, now, address, min(size, old[0]), changes) or (old[1] ^ flags) & FREED:
                    flags |= CHANGED
                blocks[i] = (address, size, flags) + block[3:]
        columns = list(zip(*blocks)) or [[]] * 7
        names = ("address", "size", "flags", "type", "allocated", "freed")
        return {
            "calls": self.calls, "moreCalls": self.more_calls, "globals": self.globals, "segments": segments,
            "blocks": dict(zip(names, columns)), "types": self.types.described, "places": self.places, "changes": changes,
            "moreChanges": len(changes) >= MAX_CHANGES or left < 0,
            "tracked": self.memory.records.found, "overflow": self.memory.records.overflow,
            "rest": self.memory.rest,
        }


def agd_map(target, thread, options):
    return Map(target, thread, options).build()

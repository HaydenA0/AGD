# Runs inside LLDB. agd calls the functions at the end through agd_call().
# agd_graph() collects what the "Structures and links" view draws: the variables
# of each function call, and the objects they point to.

import bisect
import collections
import json
import os
import re
import struct
import traceback

import lldb

MAX_CALLS = 12
MAX_OBJECTS = 400  # the most that the view can ask for
MAX_TEXT = 60
MAX_HEAP = 64 << 20
MAX_LIST = 200000  # nodes of a linked list that are followed
MAX_COUNTED = 60000  # hidden objects that are counted

# Long sequences are drawn as their first and last items with a gap between:
# (drawn completely up to this length, first items, last items)
LIST_ENDS = (12, 6, 3)
ROW_ENDS = (12, 6, 2)  # arrays of structs or pointers
CELL_ENDS = (40, 20, 4)  # arrays of plain values

# The types of the objects drawn so far, to start from one of them later.
known_objects = {}  # key -> (pointee type, numbers next to the pointer)


Record = collections.namedtuple("Record", "address size allocated_by freed_by number")


class Records:
    """What tracker.c recorded, if the program runs with it."""

    def __init__(self, target):
        self.found = False
        self.overflow = False
        self.latest = {}  # address -> Record
        self.live, self.freed = [], []  # sorted by address
        process = target.GetProcess()
        symbols = target.FindSymbols("agd_memory", lldb.eSymbolTypeData)
        if symbols.GetSize() == 0:
            return
        error = lldb.SBError()
        header = process.ReadMemory(symbols[0].GetSymbol().GetStartAddress().GetLoadAddress(target), 32, error)
        if not error.Success():
            return
        count, overflow, records, self.bad_address = struct.unpack("<4Q", header)
        self.found, self.overflow = True, overflow > 0
        if count == 0:
            return
        data = process.ReadMemory(records, count * 40, error)
        if not error.Success():
            raise RuntimeError("could not read the recorded allocations: %s" % error)
        for record in sorted(map(Record._make, struct.iter_unpack("<5Q", data))):
            self.latest[record.address] = record
            (self.freed if record.freed_by else self.live).append(record)

    def find(self, address):
        """Returns the allocation that the address belongs or belonged to."""
        if address in self.latest and not self.latest[address].freed_by:
            return self.latest[address]
        for records in (self.live, self.freed):
            i = bisect.bisect_right(records, (address, 1 << 64)) - 1
            # Freed ones can overlap, as their memory is divided up anew.
            for record in reversed(records[max(0, i - 20):i + 1]):
                if address < record.address + max(record.size, 1):
                    return record
        return None


def pick(count, ends, points, windows):
    """Returns which of count items to draw: the first and last ones, those
    around points, and the windows that the user opened."""
    complete, first, last = ends
    if count <= complete:
        return list(range(count))
    picked = set(range(first)) | set(range(count - last, count))
    for point in points:
        picked.update(range(max(0, point - 1), min(count, point + 2)))
    for start, end in windows:
        picked.update(range(max(0, start), min(count, end, start + 500)))
    picked = sorted(picked)
    # A gap of one or two items would take as much space as the items.
    result = []
    for i in picked:
        if result and 1 < i - result[-1] <= 3:
            result.extend(range(result[-1] + 1, i))
        result.append(i)
    return result


class Layout:
    """Where a type has pointers, to follow them without LLDB's slow values."""

    cache = {}

    def __init__(self, kind):
        self.name = kind.GetName()
        self.pointers = []  # (offset, field name, pointee type)
        self.collect(kind, 0, "")
        self.own = [(offset, name) for offset, name, pointee in self.pointers if pointee.GetCanonicalType().GetName() == self.name]

    @classmethod
    def of(cls, kind):
        kind = kind.GetCanonicalType()
        name = kind.GetName()
        if name not in cls.cache:
            cls.cache[name] = cls(kind)
        return cls.cache[name]

    def collect(self, kind, offset, name):
        kind = kind.GetCanonicalType()
        kind_class = kind.GetTypeClass()
        if kind_class == lldb.eTypeClassPointer:
            pointee = kind.GetPointeeType()
            if is_record(pointee) or pointee.GetCanonicalType().GetTypeClass() == lldb.eTypeClassPointer:
                self.pointers.append((offset, name, pointee))
        elif is_record(kind):
            for i in range(kind.GetNumberOfFields()):
                field = kind.GetFieldAtIndex(i)
                self.collect(field.GetType(), offset + field.GetOffsetInBytes(), field.GetName() or "")
        elif kind_class == lldb.eTypeClassArray:
            element = kind.GetArrayElementType()
            size = max(element.GetByteSize(), 1)
            for i in range(min(kind.GetByteSize() // size, 64)):
                self.collect(element, offset + i * size, name)


class Memory:
    """The program's memory regions and, for glibc, its malloc chunks."""

    def __init__(self, target):
        process = target.GetProcess()
        self.process = process
        self.records = Records(target)
        self.regions = []  # (start, end, name)
        with open("/proc/%d/maps" % process.GetProcessID()) as maps:
            for line in maps:
                parts = line.split(None, 5)
                start, end = (int(x, 16) for x in parts[0].split("-"))
                name = parts[5].strip() if len(parts) > 5 else ""
                if "r" in parts[1]:
                    self.regions.append((start, end, name))
        self.pages = {}  # page -> (start, data) of the piece around it that was read
        self.chunks = []  # where the memory returned by malloc starts
        self.sizes = []  # and how much of it is usable
        self.free = []  # and whether it is surely free; malloc hides some
        self.rest = 0  # bytes at the end of the heap that were never used
        self.own = None  # the chunk in which malloc keeps its lists of free ones
        for start, end, name in self.regions:
            if name == "[heap]":
                self.read_chunks(start, end)

    def read(self, address, size):
        error = lldb.SBError()
        data = self.process.ReadMemory(address, size, error)
        return data if error.Success() else None

    def word(self, address):
        """Returns the 8 bytes at address as a number, or None."""
        page = address >> 12
        if page not in self.pages:
            region = self.region(address)
            if region is None:
                self.pages[page] = (0, None)
            else:
                # 64 KB at once, but no further than the region.
                start = max(address >> 16 << 16, region[0])
                end = min(((address >> 16) + 1) << 16, region[1])
                piece = (start, self.read(start, end - start))
                for p in range(start >> 12, (end + 4095) >> 12):
                    self.pages[p] = piece
        start, data = self.pages[page]
        if data is None or not 0 <= address - start <= len(data) - 8:
            return None
        return struct.unpack_from("<Q", data, address - start)[0]

    def region(self, address):
        for region in self.regions:
            if region[0] <= address < region[1]:
                return region
        return None

    def read_chunks(self, start, end):
        # Each chunk has its size in the 8 bytes before the usable memory. The
        # low 4 bits of it are flags.
        if end - start > MAX_HEAP:
            return
        data = self.read(start, end - start)
        offset = 0
        while data and offset + 16 <= len(data):
            word = struct.unpack_from("<Q", data, offset + 8)[0]
            size = word & ~15
            if size < 32 or offset + size > len(data):
                break
            if not word & 1 and self.free:
                self.free[-1] = True
            if offset + size == len(data):
                self.rest = size
                break
            if offset == 0 and 512 < size < 1024:
                self.own = start + 16
            self.chunks.append(start + offset + 16)
            self.sizes.append(size - 8)
            self.free.append(False)
            offset += size

    def chunk(self, address):
        """Returns (start, size, record) of the allocation at address. Without
        a record, the size is what malloc rounded it up to."""
        record = self.records.find(address)
        if record:
            return record.address, record.size, record
        i = bisect.bisect_right(self.chunks, address) - 1
        if i >= 0 and address < self.chunks[i] + self.sizes[i]:
            return self.chunks[i], self.sizes[i], None
        # malloc gives big blocks a memory region of their own.
        region = self.region(address)
        if region and region[2] == "" and address % 4096 == 16:
            size = struct.unpack("<Q", self.read(address - 8, 8) or bytes(8))[0]
            if size & 2 and size & ~7 <= region[1] - address + 16:
                return address, (size & ~7) - 16, None
        return None


def plain(value):
    return value.GetStaticValue().GetNonSyntheticValue()


def is_char(kind):
    return kind.GetCanonicalType().GetBasicType() in (lldb.eBasicTypeChar, lldb.eBasicTypeSignedChar)


def is_record(kind):
    return kind.GetCanonicalType().GetTypeClass() in (lldb.eTypeClassStruct, lldb.eTypeClassUnion, lldb.eTypeClassClass)


class Box:
    """A variable, or an object that a pointer leads to."""

    def __init__(self, key, address, size):
        self.key, self.address, self.size = key, address, size
        self.rows = []
        self.opened = False
        self.visited = False
        self.details = {}


class List:
    """A linked list: the addresses of its nodes."""

    def __init__(self, kind, nodes, link, endless):
        self.kind, self.nodes, self.link, self.endless = kind, nodes, link, endless
        self.gaps = []  # (first hidden index, index after the last one)


class Graph:
    def __init__(self, target, thread, options):
        folder = options["folder"]
        self.target = target
        self.thread = thread
        self.folder = os.path.join(folder, "")
        self.opened, self.closed = set(options["opened"]), set(options["closed"])
        self.focus = options["focus"]
        self.windows = options["windows"]
        self.limit = max(1, min(options["limit"], MAX_OBJECTS))
        self.memory = Memory(target)
        self.describe = places(target, folder)
        self.calls = []
        self.variables = []
        self.objects = {}  # address -> Box
        self.queue = collections.deque()  # (pointer row, whether to go on from there)
        self.points = set()  # the addresses that variables lead to
        self.lists = []  # not drawn yet
        self.members = {}  # address -> (List, index)
        self.gaps = []
        self.truncated = False

    # Rows

    def add_rows(self, box, value, name, path="", level=0, numbers=()):
        """Adds the row of a value, followed by those of its fields."""
        value = plain(value)
        kind = value.GetType().GetCanonicalType()
        kind_class = kind.GetTypeClass()
        row = {"path": path, "level": level, "name": name, "type": value.GetTypeName() or "", "text": ""}
        row["_address"], row["_size"] = value.GetLoadAddress(), kind.GetByteSize()
        box.rows.append(row)
        if kind_class == lldb.eTypeClassPointer:
            self.fill_pointer(row, value, kind.GetPointeeType(), numbers)
        elif is_record(kind):
            self.add_fields(box, value, path, level + 1)
        elif kind_class == lldb.eTypeClassArray:
            self.add_elements(box, row, value, kind, path, level + 1)
        else:
            row["text"] = value.GetValue() or "?"

    def add_fields(self, box, value, path, level):
        fields = [plain(value.GetChildAtIndex(i)) for i in range(value.GetNumChildren())]
        # A field next to a pointer often holds the length of its array.
        numbers = [f.GetValueAsSigned() for f in fields if f.GetType().GetCanonicalType().GetTypeFlags() & lldb.eTypeIsInteger]
        for i, field in enumerate(fields):
            name = field.GetName() or "(unnamed)"
            self.add_rows(box, field, name, "%s/%d" % (path, i), level, numbers)

    def add_elements(self, box, row, value, kind, path, level):
        element = kind.GetArrayElementType()
        count = kind.GetByteSize() // max(element.GetByteSize(), 1)
        if is_char(element):
            row["text"] = self.text(value.GetLoadAddress(), count) or "?"
        else:
            self.add_array(box, row, value.GetLoadAddress(), element, count, path, level)

    def add_array(self, box, row, address, element, count, path, level):
        size = max(element.GetByteSize(), 1)
        element_class = element.GetCanonicalType().GetTypeClass()
        points = [(p - address) // size for p in self.points if address <= p < address + count * size]
        key = "%s|%s" % (box.key, path)
        windows = self.windows.get(key, [])

        def child(i):
            return self.target.CreateValueFromAddress("[%d]" % i, lldb.SBAddress(address + i * size, self.target), element)

        if not is_record(element) and element_class not in (lldb.eTypeClassPointer, lldb.eTypeClassArray):
            row["at"] = pick(count, CELL_ENDS, points, windows)
            row["cells"] = [plain(child(i)).GetValue() or "?" for i in row["at"]]
            row["count"], row["sequence"] = count, key
            return

        # Runs of NULL, like the empty buckets of a hash map, become one item.
        items = [(i, i + 1) for i in range(count)] if count <= 2 or element_class != lldb.eTypeClassPointer else []
        if not items:
            for i in range(count):
                null = self.memory.word(address + i * 8) == 0
                if null and items and was_null:
                    items[-1] = (items[-1][0], i + 1)
                else:
                    items.append((i, i + 1))
                was_null = null
        starts = [start for start, _ in items]

        def item(i):
            return bisect.bisect_right(starts, i) - 1

        picked = pick(len(items), ROW_ENDS, [item(p) for p in points], [(item(a), item(b - 1) + 1) for a, b in windows])
        following = 0
        for i in picked:
            start, end = items[i]
            self.add_gap_row(box, key, following, start, count, level)
            following = end
            if end - start > 2:
                box.rows.append({"path": "%s/%d" % (path, start), "level": level, "name": "[%d … %d]" % (start, end - 1), "type": "", "text": "NULL"})
            else:
                for n in range(start, end):
                    self.add_rows(box, child(n), "[%d]" % n, "%s/%d" % (path, n), level)
        self.add_gap_row(box, key, following, count, count, level)

    def add_gap_row(self, box, key, start, end, count, level):
        if end > start:
            box.rows.append({"path": "%s/gap%d" % (key, start), "level": level, "name": "", "type": "", "text": "",
                             "gap": {"sequence": key, "from": start, "to": end, "count": count}})

    def fill_pointer(self, row, value, pointee, numbers):
        address = value.GetValueAsUnsigned()
        row["text"] = "0x%x" % address
        if address == 0:
            row["text"] = "NULL"
            return
        canonical = pointee.GetCanonicalType()
        if canonical.GetTypeClass() == lldb.eTypeClassFunction or canonical.GetBasicType() == lldb.eBasicTypeVoid:
            return
        region = self.memory.region(address)
        if region is None:
            row["invalid"] = True
        elif is_char(pointee):
            row["text"] = self.text(address, MAX_TEXT + 1) or row["text"]
        elif canonical.GetByteSize() and not (pointee.GetName() or "").startswith("_IO_"):
            row["_target"], row["_pointee"], row["_numbers"] = address, pointee, numbers
            row["_region"] = region

    def text(self, address, size):
        size = min(size, MAX_TEXT + 1)
        data = self.memory.read(address, size)
        if data is None:  # the end may be in memory that can't be read
            data = self.memory.read(address, min(size, 4096 - address % 4096))
        if data is None:
            return None
        text = data.split(b"\0")[0].decode("utf-8", "replace")
        return json.dumps(text[:MAX_TEXT], ensure_ascii=False) + ("…" if len(text) > MAX_TEXT else "")

    # Boxes

    def add_calls(self):
        for i in range(1000):
            frame = self.thread.GetFrameAtIndex(i)
            if not frame.IsValid() or len(self.calls) == MAX_CALLS:
                break
            line = frame.GetLineEntry()
            path = os.path.realpath(line.GetFileSpec().fullpath or "")
            if not path.startswith(self.folder):
                continue
            # The frame's address tells calls of the same function apart.
            key = "%x" % frame.GetCFA()
            call = {"key": key, "name": frame.GetFunctionName(), "line": line.GetLine(), "variables": []}
            self.calls.append(call)
            used = {}
            for value in frame.GetVariables(True, True, False, True):
                name = value.GetName() or "?"
                used[name] = used.get(name, 0) + 1
                unique = name if used[name] == 1 else "%s#%d" % (name, used[name])
                box = Box("%s/%s" % (key, unique), value.GetLoadAddress(), value.GetByteSize())
                if value.GetDeclaration().GetLine() > line.GetLine():
                    # The program hasn't got to it, so it holds leftovers.
                    box.rows.append({"path": "", "level": 0, "name": name, "type": value.GetTypeName(), "text": "not set yet", "unset": True})
                else:
                    self.add_rows(box, value, name)
                box.opened = box.key in self.opened
                call["variables"].append(box)
                self.variables.append(box)

    def count_elements(self, row, size, usable):
        """Returns how many elements fit, and whether that number is exact."""
        # malloc rounds the size up, by less than 16 bytes or to at least 24.
        least = 1 if usable == 24 else usable - 15
        fitting = [n for n in range(max(1, least // size), usable // size + 1) if least <= n * size <= usable]
        for number in row["_numbers"]:
            if number in fitting:
                return number, True
        if is_record(row["_pointee"]) and 1 in fitting:
            return 1, True
        return max(usable // size, 1), len(fitting) == 1

    def add_object(self, row, start, usable, record=None):
        """Adds the object at start, with the type that the pointer has."""
        kind = row["_pointee"]
        size = kind.GetByteSize()
        if record:
            count, exact = max(record.size // size, 1), True
        else:
            count, exact = self.count_elements(row, size, usable) if usable else (1, True)
        box = Box("%x" % start, start, max(usable, size))
        box.title = row["_pointee"].GetName() + ("[%s%d]" % ("" if exact else "up to ", count) if count > 1 else "")
        box.region = "heap" if self.memory.chunk(start) else "static"
        box.kind, box.count = kind, count
        known_objects[box.key] = (kind, row["_numbers"])
        if count > 1:
            first = {"path": "", "level": 0, "name": "", "type": box.title, "text": "", "_address": start, "_size": count * size}
            box.rows.append(first)
            self.add_array(box, first, start, kind, count, "", 1)
        else:
            value = self.target.CreateValueFromAddress("object", lldb.SBAddress(start, self.target), kind)
            self.add_rows(box, value, "")
        if record:
            box.details = {"bytes": record.size, "allocated": self.describe(record.allocated_by)}
            if record.size < size:
                box.details["needed"] = size
            if record.freed_by:
                box.details["freed"] = self.describe(record.freed_by)
                for leftover in box.rows:  # its pointers mean nothing any more
                    leftover.pop("_target", None)
        self.objects[start] = box
        return box

    def find(self, address):
        if address in self.objects:
            return self.objects[address]
        for box in list(self.objects.values()) + self.variables:
            if box.address <= address < box.address + max(box.size, 1):
                return box
        return None

    # Linked lists

    def next_link(self, box):
        """Returns the offset of the pointer to the next node, or None if the
        object isn't the node of a list."""
        if box.count != 1 or not is_record(box.kind) or "freed" in box.details:
            return None
        own = Layout.of(box.kind).own
        if len(own) == 1:
            return own[0][0]
        if len(own) != 2:
            return None
        # With two links it is either a doubly linked list or a tree. In a list,
        # the node that one of them leads to has the other one leading back.
        word = self.memory.word
        back = []
        for (offset, _), (other, _) in (own, own[::-1]):
            neighbor = word(box.address + offset)
            if neighbor and word(neighbor + other) == box.address:
                back.append(offset)
        if not back:
            return None
        for (offset, _), (_, name) in (own, own[::-1]):
            if re.search("prev|back|before", name, re.IGNORECASE):
                return offset
        return back[0]

    def add_list(self, box, link):
        """Follows the list from box on. It is drawn later by draw_list."""
        nodes, seen = [box.address], {box.address}
        endless = False
        records = self.memory.records.latest
        while True:
            last = nodes[-1]
            record = records.get(last)
            if (len(nodes) > 1 and "%x" % last in self.closed) or (record and record.freed_by):
                break
            address = self.memory.word(last + link)
            if not address or address in seen or self.memory.word(address + link) is None:
                break
            if address in self.members:
                # Another variable led to the rest of this list earlier.
                rest, index = self.members[address]
                if rest in self.lists and index == 0 and rest.link == link:
                    self.lists.remove(rest)
                    nodes += rest.nodes
                    endless = rest.endless
                else:
                    self.points.add(address)
                break
            if len(nodes) == MAX_LIST:
                endless = True
                break
            nodes.append(address)
            seen.add(address)
        found = List(box.kind, nodes, link, endless)
        for i, address in enumerate(nodes):
            self.members[address] = (found, i)
        self.lists.append(found)

    def draw_list(self, found):
        nodes = found.nodes
        key = "list/%x" % nodes[0]
        # Everything that is drawn already has to be part of it.
        points = [i for i in (self.members[p][1] for p in self.points | self.objects.keys() if self.members.get(p, (None,))[0] is found) if i > 0]
        picked = pick(len(nodes), LIST_ENDS, points, self.windows.get(key, []))
        following = 0
        for i in picked:
            if i > following:
                found.gaps.append((following, i))
                self.gaps.append({"key": "gap/%x" % nodes[following], "address": nodes[following], "next": nodes[i],
                                  "gap": {"sequence": key, "from": following, "to": i, "count": len(nodes), "endless": found.endless}})
            following = i + 1
            address = nodes[i]
            box = self.objects.get(address)
            if box is None:
                row = {"_pointee": found.kind, "_numbers": ()}
                chunk = self.memory.chunk(address)
                box = self.add_object(row, *chunk) if chunk and chunk[0] == address else self.add_object(row, address, 0)
            if len(picked) < len(nodes):
                box.details.update(index=i, sequence=key)
            box.visited = True
            box.opened = i == 0 or box.key not in self.closed
            if box.opened:
                # Going back would draw all earlier nodes one by one.
                back = {address + offset for offset, _ in Layout.of(found.kind).own if offset != found.link}
                self.queue.extend((row, True) for row in box.rows if "_target" in row and row.get("_address") not in back)

    # Following pointers

    def visit(self, box, go_on):
        box.opened = box.key in self.opened or (go_on and box.key not in self.closed)
        if not box.opened:
            return
        link = self.next_link(box)
        if link is not None and box.address not in self.members:
            self.add_list(box, link)
        else:
            self.queue.extend((row, True) for row in box.rows if "_target" in row)

    def follow(self):
        later = []  # pointers into the middle of something
        while True:
            direct = True
            if self.queue:
                row, go_on = self.queue.popleft()
            elif self.lists:
                self.draw_list(self.lists.pop(0))
                continue
            elif later:
                row, go_on = later.pop(0)
                direct = False
            else:
                return
            address = row["_target"]
            box = self.find(address)
            if box is None and address in self.members:
                continue
            if box is None:
                chunk = self.memory.chunk(address)
                if chunk and chunk[0] != address and direct:
                    later.append((row, go_on))
                    continue
                if len(self.objects) >= self.limit:
                    self.truncated = True
                    continue
                if chunk and (address - chunk[0]) % row["_pointee"].GetByteSize() == 0:
                    box = self.add_object(row, *chunk)
                elif row["_region"][2] == "[stack]":
                    row["invalid"] = True  # a call that has returned
                    continue
                else:
                    box = self.add_object(row, address, 0)
            if box.address in self.objects and not box.opened and (go_on or not box.visited):
                box.visited = True
                self.visit(box, go_on)

    def start_from_focus(self):
        """Draws only what the chosen object leads to. Returns whether it can."""
        if not self.focus or self.focus not in known_objects:
            return False
        address = int(self.focus, 16)
        region = self.memory.region(address)
        if region is None:
            return False
        kind, numbers = known_objects[self.focus]
        self.closed.discard(self.focus)
        self.queue.append(({"_target": address, "_pointee": kind, "_numbers": numbers, "_region": region}, True))
        return True

    def build(self):
        self.add_calls()
        for box in self.variables:
            self.points.update(row["_target"] for row in box.rows if "_target" in row)
        focused = self.start_from_focus()
        if not focused:
            for box in self.variables:
                direct = len(box.rows) == 1 and "_target" in box.rows[0]
                if direct:
                    self.queue.append((box.rows[0], False))
                elif box.opened:
                    self.queue.extend((row, True) for row in box.rows if "_target" in row)
        self.follow()

        self.counted = set(self.objects) | set(self.members)
        # Objects first: hidden ones count for the object before them, and not for
        # a variable far away.
        for box in list(self.objects.values()) + self.variables:
            box.links = box.cut = False
            for row in box.rows:
                if "_target" in row and not row.get("invalid"):
                    box.links = True
                    self.link(row)
                    # It is open, but there was no room left for what follows.
                    box.cut = box.cut or (box.opened and row.get("hidden", False))
        # A plain pointer variable has nothing to open: what it points to does.
        for call in self.calls:
            call["variables"] = [self.output(b, links=b.links and len(b.rows) > 1) for b in call["variables"]]
        objects = [dict(self.output(b, links=b.links), title=b.title, region=b.region, address="0x%x" % b.address,
                        cut=b.cut, label=self.label(b), **b.details) for b in self.objects.values()]
        for gap in self.gaps:
            row = {"path": "", "level": 0, "name": "", "type": "", "text": "", "to": {"box": "%x" % gap["next"], "path": ""}}
            objects.append({"key": gap["key"], "gap": gap["gap"], "rows": [row], "open": True, "links": False, "title": "", "region": "heap"})
        return {"calls": self.calls, "objects": objects, "truncated": self.truncated, "focused": focused,
                "tracked": self.memory.records.found, "overflow": self.memory.records.overflow}

    def label(self, box):
        """Returns the values that stand for a node when it is drawn small."""
        if box.count != 1 or not is_record(box.kind) or not Layout.of(box.kind).own:
            return None
        values = [row["text"] for row in box.rows if row["level"] == 1 and row["text"] and "_target" not in row
                  and "to" not in row and row["text"] != "NULL" and not row["text"].startswith("0x")]
        return ": ".join(values[:2])

    def link(self, row):
        """Sets what the pointer leads to, if that is drawn."""
        address = row["_target"]
        box = self.find(address)
        if box is None and address in self.members:
            found, index = self.members[address]
            for start, end in found.gaps:
                if start <= index < end:
                    row["to"] = {"box": "gap/%x" % found.nodes[start], "path": ""}
                    return
        if box is None:
            row["hidden"] = True
            row["start"] = "%x" % address  # the user can start from there
            known_objects.setdefault(row["start"], (row["_pointee"], row["_numbers"]))
            row["behind"], row["uncounted"] = self.count(address, row["_pointee"])
            return
        path = ""
        if address != box.address:
            for other in box.rows:
                if other.get("_address") == address:
                    path = other["path"]
                    break
        row["to"] = {"box": box.key, "path": path}

    def count(self, address, kind):
        """Counts the objects from address on that aren't drawn. Returns the
        number, and whether there are more."""
        found = 0
        todo = [(address, kind)]
        while todo:
            address, kind = todo.pop()
            if address in self.counted:
                continue
            if len(self.counted) > MAX_COUNTED + len(self.objects) + len(self.members):
                return found, True
            if self.memory.word(address) is None:
                continue
            self.counted.add(address)
            found += 1
            for offset, _, pointee in Layout.of(kind).pointers:
                target = self.memory.word(address + offset)
                if target:
                    todo.append((target, pointee))
            if not is_record(kind) and kind.GetCanonicalType().GetTypeClass() == lldb.eTypeClassPointer:
                chunk = self.memory.chunk(address)
                pointee = kind.GetCanonicalType().GetPointeeType()
                if chunk and is_record(pointee):
                    for i in range(1, min(chunk[1] // 8, MAX_COUNTED)):
                        target = self.memory.word(address + i * 8)
                        if target:
                            todo.append((target, pointee))
        return found, False

    def output(self, box, links):
        rows = [{k: v for k, v in row.items() if not k.startswith("_")} for row in box.rows]
        return {"key": box.key, "rows": rows, "open": box.opened, "links": links}


def places(target, folder):
    """Returns a function that describes the code a return address leads to."""
    folder = os.path.join(folder, "")
    known = {}

    def describe(address):
        if address not in known:
            # The call is before the address that it returns to.
            where = target.ResolveLoadAddress(address - 1)
            line = where.GetLineEntry()
            path = os.path.realpath(line.GetFileSpec().fullpath or "")
            inside = path.startswith(folder)
            known[address] = {
                "path": path[len(folder):] if inside else "",
                "line": line.GetLine() if inside else 0,
                "function": where.GetFunction().GetName() or where.GetSymbol().GetName() or "?",
            }
        return known[address]

    return describe


def agd_graph(target, thread, options):
    return Graph(target, thread, options).build()


def agd_bad_free_info(target, thread, options):
    records = Records(target)
    describe = places(target, options["folder"])
    record = records.latest.get(records.bad_address)
    return {
        "address": "0x%x" % records.bad_address,
        "allocated": describe(record.allocated_by) if record else None,
        "freed": describe(record.freed_by) if record and record.freed_by else None,
    }


def agd_leaks(target, thread, options):
    records = Records(target)
    describe = places(target, options["folder"])
    leaks = {}
    for record in records.latest.values():
        if record.freed_by:
            continue
        where = describe(record.allocated_by)
        if where["path"]:  # the C library keeps some memory for itself
            leak = leaks.setdefault((where["path"], where["line"]), {"where": where, "blocks": 0, "bytes": 0})
            leak["blocks"] += 1
            leak["bytes"] += record.size
    return {"overflow": records.overflow, "leaks": [leaks[key] for key in sorted(leaks)]}


def agd_call(function, arguments):
    """arguments is JSON as hex. The result is written to the file it names."""
    options = json.loads(bytes.fromhex(arguments))
    try:
        target = lldb.debugger.GetSelectedTarget()
        thread = target.GetProcess().GetThreadByID(options["thread"])
        result = function(target, thread, options)
    except Exception:
        result = {"error": traceback.format_exc()}
    with open(options["result"], "w") as file:
        json.dump(result, file)

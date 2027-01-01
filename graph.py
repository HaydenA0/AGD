# Runs inside LLDB. agd_graph() collects what the "Structures and links" view
# draws: the variables of each function call, and the objects they point to.

import bisect
import json
import os
import struct
import traceback

import lldb

MAX_CALLS = 12
MAX_OBJECTS = 150
MAX_ROWS = 32  # elements drawn of an array of structs or pointers
MAX_CELLS = 64  # elements drawn of an array of plain values
MAX_TEXT = 60
MAX_HEAP = 64 << 20


class Memory:
    """The program's memory regions and, for glibc, its malloc chunks."""

    def __init__(self, process):
        self.process = process
        self.regions = []  # (start, end, name)
        with open("/proc/%d/maps" % process.GetProcessID()) as maps:
            for line in maps:
                parts = line.split(None, 5)
                start, end = (int(x, 16) for x in parts[0].split("-"))
                name = parts[5].strip() if len(parts) > 5 else ""
                if "r" in parts[1]:
                    self.regions.append((start, end, name))
        self.chunks = []  # where the memory returned by malloc starts
        self.sizes = []  # and how much of it is usable
        for start, end, name in self.regions:
            if name == "[heap]":
                self.read_chunks(start, end)

    def read(self, address, size):
        error = lldb.SBError()
        data = self.process.ReadMemory(address, size, error)
        return data if error.Success() else None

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
            size = struct.unpack_from("<Q", data, offset + 8)[0] & ~15
            if size < 32 or offset + size > len(data):
                break
            self.chunks.append(start + offset + 16)
            self.sizes.append(size - 8)
            offset += size

    def chunk(self, address):
        """Returns (start, usable size) of the malloc chunk at address."""
        i = bisect.bisect_right(self.chunks, address) - 1
        if i >= 0 and address < self.chunks[i] + self.sizes[i]:
            return self.chunks[i], self.sizes[i]
        # malloc gives big blocks a memory region of their own.
        region = self.region(address)
        if region and region[2] == "" and address % 4096 == 16:
            size = struct.unpack("<Q", self.read(address - 8, 8) or bytes(8))[0]
            if size & 2 and size & ~7 <= region[1] - address + 16:
                return address, (size & ~7) - 16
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


class Graph:
    def __init__(self, target, thread, folder, opened, closed):
        self.target = target
        self.thread = thread
        self.folder = os.path.join(folder, "")
        self.opened, self.closed = set(opened), set(closed)
        self.memory = Memory(target.GetProcess())
        self.calls = []
        self.variables = []
        self.objects = {}  # address -> Box
        self.queue = []  # (pointer row, whether to go on from there)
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
            return
        element_class = element.GetCanonicalType().GetTypeClass()
        nested = is_record(element) or element_class in (lldb.eTypeClassPointer, lldb.eTypeClassArray)
        shown = min(count, MAX_ROWS if nested else MAX_CELLS)
        if count > shown:
            row["more"] = count - shown
        if nested:
            for i in range(shown):
                self.add_rows(box, value.GetChildAtIndex(i), "[%d]" % i, "%s/%d" % (path, i), level)
        else:
            row["cells"] = [plain(value.GetChildAtIndex(i)).GetValue() or "?" for i in range(shown)]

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

    def add_object(self, row, start, usable):
        """Adds the object at start, with the type that the pointer has."""
        kind = row["_pointee"]
        size = kind.GetByteSize()
        count, exact = self.count_elements(row, size, usable) if usable else (1, True)
        if count > 1:
            kind = kind.GetArrayType(min(count, 1 << 20))
        value = self.target.CreateValueFromAddress("object", lldb.SBAddress(start, self.target), kind)
        box = Box("%x" % start, start, max(usable, size))
        box.title = row["_pointee"].GetName() + ("[%s%d]" % ("" if exact else "up to ", count) if count > 1 else "")
        box.region = "heap" if usable else "static"
        self.add_rows(box, value, "")
        self.objects[start] = box
        return box

    def find(self, address):
        for box in list(self.objects.values()) + self.variables:
            if box.address <= address < box.address + max(box.size, 1):
                return box
        return None

    def visit(self, box, go_on):
        box.opened = box.key in self.opened or (go_on and box.key not in self.closed)
        if box.opened:
            self.queue += [(row, True) for row in box.rows if "_target" in row]

    def follow(self):
        later = []  # pointers into the middle of something
        while self.queue or later:
            if self.queue:
                row, go_on = self.queue.pop(0)
                direct = True
            else:
                row, go_on = later.pop(0)
                direct = False
            address = row["_target"]
            box = self.find(address)
            if box is None:
                chunk = self.memory.chunk(address)
                if chunk and chunk[0] != address and direct:
                    later.append((row, go_on))
                    continue
                if len(self.objects) == MAX_OBJECTS:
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

    def build(self):
        self.add_calls()
        for box in self.variables:
            direct = len(box.rows) == 1 and "_target" in box.rows[0]
            if direct:
                self.queue.append((box.rows[0], False))
            elif box.opened:
                self.queue += [(row, True) for row in box.rows if "_target" in row]
        self.follow()
        for box in self.variables + list(self.objects.values()):
            box.links = False
            for row in box.rows:
                if "_target" in row and not row.get("invalid"):
                    box.links = True
                    self.link(row)
        # A plain pointer variable has nothing to open: what it points to does.
        for call in self.calls:
            call["variables"] = [self.output(b, links=b.links and len(b.rows) > 1) for b in call["variables"]]
        objects = [dict(self.output(b, links=b.links), title=b.title, region=b.region, address="0x%x" % b.address) for b in self.objects.values()]
        return {"calls": self.calls, "objects": objects, "truncated": self.truncated}

    def link(self, row):
        """Sets what the pointer leads to, if that is drawn."""
        address = row["_target"]
        box = self.find(address)
        if box is None:
            row["hidden"] = True
            return
        path = ""
        if address != box.address:
            for other in box.rows:
                if other.get("_address") == address:
                    path = other["path"]
                    break
        row["to"] = {"box": box.key, "path": path}

    def output(self, box, links):
        rows = [{k: v for k, v in row.items() if not k.startswith("_")} for row in box.rows]
        return {"key": box.key, "rows": rows, "open": box.opened, "links": links}


def agd_graph(arguments):
    """arguments is JSON as hex. The result is written to the file it names."""
    options = json.loads(bytes.fromhex(arguments))
    try:
        target = lldb.debugger.GetSelectedTarget()
        thread = target.GetProcess().GetThreadByID(options["thread"])
        result = Graph(target, thread, options["folder"], options["opened"], options["closed"]).build()
    except Exception:
        result = {"error": traceback.format_exc()}
    with open(options["result"], "w") as file:
        json.dump(result, file)

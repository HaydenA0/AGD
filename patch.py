# Changes what LLDB sees of a program's debug info, see separateUsize in
# debuginfo.go. LLDB has the file mapped privately, so writing to the mapping
# changes neither the file nor the program that runs.
def agd_patch(path, patches):
    import base64
    import json
    import os

    with open(patches) as f:
        changes = [(p["offset"], base64.b64decode(p["bytes"])) for p in json.load(f)]
    changes.sort()
    file = os.stat(path)
    with open("/proc/self/maps") as maps, open("/proc/self/mem", "r+b", 0) as memory:
        for line in maps.readlines():
            # address, permissions, offset, device, inode, path
            parts = line.split(None, 5)
            if len(parts) < 6 or int(parts[4]) != file.st_ino or parts[1][3] != "p" or "x" in parts[1]:
                continue
            if os.path.realpath(parts[5].rstrip("\n")) != os.path.realpath(path):
                continue
            start, end = (int(x, 16) for x in parts[0].split("-"))
            first = int(parts[2], 16)
            for offset, data in changes:
                address = start + offset - first
                if start <= address and address + len(data) <= end:
                    memory.seek(address)
                    memory.write(data)

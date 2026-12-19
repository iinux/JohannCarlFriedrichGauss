#!/usr/bin/env python3
"""随机循环播放音乐，支持交互式切歌。

默认扫描 ./data/downloads 下的所有音频文件，随机打乱顺序逐个播放，
播完一轮后重新打乱，循环往复。播放过程中可用键盘实时控制。

快捷键:
    空格            暂停 / 继续
    n / →           下一首
    p / ←           上一首
    v / +          音量 +10%
    V / -          音量 -10%
    r              重新打乱，开始新一轮
    s              显示当前状态
    q / Ctrl+C     退出

启动时会先打印本轮随机生成的播放顺序，并询问从第几首开始播放：
输入序号直接开始，回车默认第 1 首，r 重新打乱，q 退出。

用法:
    ./player.py                      # 随机循环播放 data/downloads
    ./player.py --start 5            # 跳过交互选择，直接从第 5 首开始
    ./player.py --dir ~/Music        # 指定目录
    ./player.py --list               # 只列出曲目，不播放
    ./player.py --no-loop            # 播放一轮后退出
    ./player.py --volume 0.5         # 音量 0.0 ~ 1.0
"""

from __future__ import annotations

import argparse
import os
import queue
import random
import select
import shutil
import signal
import subprocess
import sys
import threading
import time
from pathlib import Path

AUDIO_EXT = {".mp3", ".m4a", ".flac", ".wav", ".aac", ".ogg", ".opus", ".wma", ".aiff", ".alac"}
DEFAULT_DIR = Path(__file__).resolve().parent / "data" / "downloads"


# --------------------------------------------------------------------------- #
# 曲目扫描
# --------------------------------------------------------------------------- #
def find_tracks(root: Path) -> list[Path]:
    """递归收集目录下的音频文件。"""
    if not root.exists():
        sys.exit(f"目录不存在: {root}")
    if root.is_file():
        return [root]
    tracks = sorted(p for p in root.rglob("*") if p.is_file() and p.suffix.lower() in AUDIO_EXT)
    if not tracks:
        sys.exit(f"目录里没有找到音频文件: {root}")
    return tracks


# --------------------------------------------------------------------------- #
# 按键监听
# --------------------------------------------------------------------------- #
class KeyListener:
    """后台线程以 raw 模式读取按键，把事件送进队列。"""

    def __init__(self, events: queue.Queue):
        self.events = events
        self.enabled = False
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None
        self._fd: int | None = None
        self._saved = None

    def start(self) -> None:
        if not sys.stdin.isatty():
            print("（标准输入不是终端，交互按键不可用，将自动连续播放）\n")
            return
        try:
            import termios
            import tty

            self._fd = sys.stdin.fileno()
            self._saved = termios.tcgetattr(self._fd)
            tty.setcbreak(self._fd)
        except Exception:
            self._fd = None
            return
        self.enabled = True
        self._thread = threading.Thread(target=self._loop, daemon=True)
        self._thread.start()

    def _read_key(self) -> str | None:
        try:
            ch = os.read(self._fd, 1).decode("utf-8", "ignore")
        except OSError:
            return None
        if ch != "\x1b":
            return ch
        # 方向键等以 ESC 开头的转义序列
        seq = ""
        while len(seq) < 2:
            ready, _, _ = select.select([self._fd], [], [], 0.3)
            if not ready:
                break
            try:
                seq += os.read(self._fd, 1).decode("utf-8", "ignore")
            except OSError:
                break
        return {"[C": "right", "[D": "left", "[A": "up", "[B": "down"}.get(seq, "esc")

    def _loop(self) -> None:
        while not self._stop.is_set():
            key = self._read_key()
            if key is None:
                break
            self.events.put(key)

    def stop(self) -> None:
        self._stop.set()
        if self._fd is not None and self._saved is not None:
            try:
                import termios

                termios.tcsetattr(self._fd, termios.TCSADRAIN, self._saved)
            except Exception:
                pass
            self._fd = None


# --------------------------------------------------------------------------- #
# 播放器
# --------------------------------------------------------------------------- #
def pick_player(preferred: str | None) -> str:
    if preferred:
        if shutil.which(preferred) is None:
            sys.exit(f"找不到播放器: {preferred}")
        return preferred
    for name in ("afplay", "ffplay"):
        if shutil.which(name):
            return name
    sys.exit("系统里没有可用的播放器 (afplay / ffplay)")


def build_command(player: str, volume: float, path: Path) -> list[str]:
    if player == "ffplay":
        return ["ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet",
                "-volume", str(int(volume * 100)), str(path)]
    return ["afplay", "-v", f"{volume:.2f}", str(path)]


class Player:
    def __init__(self, tracks: list[Path], args: argparse.Namespace, events: queue.Queue):
        self.tracks = tracks
        self.args = args
        self.events = events
        self.backend = pick_player(args.player)
        self.volume = args.volume
        self.order: list[Path] = []
        self.pos = 0
        self.round_no = 0
        self.history: list[Path] = []
        self.proc: subprocess.Popen | None = None
        self.total = 0
        self.paused = False

    # -- 播放控制 ---------------------------------------------------------- #
    def stop_proc(self) -> None:
        if self.proc and self.proc.poll() is None:
            # 被 SIGSTOP 冻结的进程收不到 SIGTERM，先唤醒再终止
            if self.paused:
                self._resume_process()
            self.proc.terminate()
            try:
                self.proc.wait(timeout=1)
            except subprocess.TimeoutExpired:
                self.proc.kill()
        self.proc = None
        self.paused = False

    def _resume_process(self) -> None:
        if self.proc is None:
            return
        try:
            os.kill(self.proc.pid, signal.SIGCONT)
        except (ProcessLookupError, OSError):
            pass
        self.paused = False

    def toggle_pause(self) -> None:
        """暂停 / 继续当前这首（SIGSTOP 冻结进程，播放位置不丢）。"""
        if self.proc is None or self.proc.poll() is not None:
            print("  (当前没有正在播放的曲目)")
            return
        if self.paused:
            self._resume_process()
            print(f"  (继续播放) {self.current.name if self.current else ''}", flush=True)
        else:
            try:
                os.kill(self.proc.pid, signal.SIGSTOP)
            except (ProcessLookupError, OSError) as exc:
                print(f"  ! 暂停失败: {exc}", file=sys.stderr)
                return
            self.paused = True
            print(f"  (已暂停) {self.current.name if self.current else ''}", flush=True)

    def start_track(self, path: Path) -> None:
        self.stop_proc()
        stamp = time.strftime("%H:%M:%S")
        print(f"[{stamp}] ({self.pos + 1}/{len(self.order)}) {path.name}", flush=True)
        try:
            self.proc = subprocess.Popen(build_command(self.backend, self.volume, path))
            self.total += 1
        except OSError as exc:
            print(f"  ! 播放出错: {exc}", file=sys.stderr)
            self.proc = None

    @property
    def current(self) -> Path | None:
        if not self.order:
            return None
        return self.order[self.pos]

    def new_round(self) -> None:
        self.order = self.tracks[:]
        random.shuffle(self.order)
        self.round_no += 1
        self.pos = 0
        print(f"\n—— 第 {self.round_no} 轮 ——", flush=True)
        print(f"本轮播放顺序（共 {len(self.order)} 首）:", flush=True)
        for i, path in enumerate(self.order, 1):
            print(f"  {i:3d}. {path.name}", flush=True)

    def next_track(self) -> bool:
        """切到下一首，返回 False 表示应当结束播放。"""
        cur = self.current
        if cur is not None:
            self.history.append(cur)
        self.pos += 1
        if self.pos >= len(self.order):
            if self.args.no_loop:
                return False
            self.new_round()
        self.start_track(self.order[self.pos])
        return True

    def prev_track(self) -> None:
        """切回上一首；没有历史时重播当前这首。"""
        if self.history:
            path = self.history.pop()
            if path in self.order:
                self.pos = self.order.index(path)
            print("  (上一首)")
            self.start_track(path)
        else:
            print("  (已是最前一首，重播当前)")
            cur = self.current
            if cur is not None:
                self.start_track(cur)

    def change_volume(self, delta: float) -> None:
        self.volume = max(0.0, min(1.0, round(self.volume + delta, 2)))
        print(f"  音量: {self.volume * 100:.0f}%")
        cur = self.current
        if cur is not None:
            self.start_track(cur)  # afplay 音量在启动时生效，重启当前这首

    def status(self) -> None:
        cur = self.current.name if self.current else "-"
        state = "已暂停" if self.paused else "播放中"
        print(f"  状态: 第 {self.round_no} 轮 | 第 {self.pos + 1}/{len(self.order)} 首 | "
              f"{state} | 音量 {self.volume * 100:.0f}% | 累计 {self.total} 首")
        print(f"  当前: {cur}")

    # -- 主循环 ------------------------------------------------------------ #
    def run(self) -> None:
        self.start_track(self.order[self.pos])

        while True:
            try:
                key = self.events.get(timeout=0.3)
            except queue.Empty:
                if self.proc is not None and self.proc.poll() is not None:
                    # 当前这首自然播放结束
                    if not self.next_track():
                        break
                continue

            if key in (" ", "\t"):
                self.toggle_pause()
            elif key in ("n", "right", "\r", "\n"):
                if not self.next_track():
                    break
            elif key in ("p", "left"):
                self.prev_track()
            elif key in ("v", "+", "="):
                self.change_volume(0.1)
            elif key in ("V", "-", "_"):
                self.change_volume(-0.1)
            elif key == "r":
                self.new_round()
                self.start_track(self.order[self.pos])
            elif key == "s":
                self.status()
            elif key in ("q", "\x03", "\x04"):
                break


# --------------------------------------------------------------------------- #
def choose_start(player: Player) -> bool:
    """让用户选择从本轮顺序的第几首开始播放。返回 False 表示用户选择退出。"""
    total = len(player.order)
    while True:
        prompt = f"从第几首开始播放？ [1-{total}，直接回车 = 1，r = 重新打乱，q = 退出] "
        try:
            answer = input(prompt).strip()
        except (EOFError, KeyboardInterrupt):
            print()
            return True
        if not answer:
            player.pos = 0
            return True
        low = answer.lower()
        if low == "q":
            return False
        if low == "r":
            player.new_round()
            continue
        if answer.isdigit() and 1 <= int(answer) <= total:
            player.pos = int(answer) - 1
            return True
        print(f"输入无效，请输入 1-{total} 之间的数字。")


def main() -> int:
    parser = argparse.ArgumentParser(description="随机循环播放音乐（支持交互切歌）")
    parser.add_argument("--dir", type=Path, default=DEFAULT_DIR, help="音乐目录（默认 data/downloads）")
    parser.add_argument("--volume", type=float, default=1.0, help="音量 0.0~1.0（默认 1.0）")
    parser.add_argument("--no-loop", action="store_true", help="只播放一轮，不循环")
    parser.add_argument("--gap", type=float, default=0.0, help="两首歌之间的间隔秒数")
    parser.add_argument("--player", choices=["afplay", "ffplay"], default=None, help="指定播放器")
    parser.add_argument("--list", action="store_true", help="只列出曲目，不播放")
    parser.add_argument("--start", type=int, default=None, help="跳过交互选择，直接从第 N 首开始")
    args = parser.parse_args()

    if not 0.0 <= args.volume <= 1.0:
        sys.exit("--volume 需要在 0.0 ~ 1.0 之间")

    tracks = find_tracks(args.dir)
    if args.list:
        for i, path in enumerate(tracks, 1):
            print(f"{i:3d}. {path.name}")
        print(f"\n共 {len(tracks)} 首")
        return 0

    events: queue.Queue = queue.Queue()

    player = Player(tracks, args, events)
    print(f"目录: {args.dir}")
    print(f"曲目: {len(tracks)} 首 | 播放器: {player.backend} | 音量: {args.volume:g}\n")

    # 先排好本轮顺序并展示，再让用户挑起始曲目
    player.new_round()
    if args.start is not None:
        if not 1 <= args.start <= len(player.order):
            sys.exit(f"--start 需要在 1-{len(player.order)} 之间")
        player.pos = args.start - 1
    elif sys.stdin.isatty():
        if not choose_start(player):
            print("已退出。")
            return 0
    else:
        player.pos = 0

    keys = KeyListener(events)
    keys.start()
    if keys.enabled:
        print("按键: 空格 暂停/继续 | n/→ 下一首 | p/← 上一首 | +/- 音量 | r 重新打乱 | s 状态 | q 退出")
    print()

    try:
        player.run()
    except KeyboardInterrupt:
        pass
    finally:
        player.stop_proc()
        keys.stop()

    print(f"已停止，累计播放 {player.total} 首。")
    return 0


if __name__ == "__main__":
    sys.exit(main())

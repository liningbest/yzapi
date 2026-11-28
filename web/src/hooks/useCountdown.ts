import { useEffect, useState } from 'react';
import { dayjs } from '@/utils/format';

/** Returns "mm:ss" remaining until `until`, ticking each second; empty string when passed or absent. */
export function useCountdown(until: string | null | undefined): string {
  const [text, setText] = useState('');
  useEffect(() => {
    if (!until) {
      setText('');
      return;
    }
    const target = dayjs(until);
    if (!target.isValid()) {
      setText('');
      return;
    }
    let id: number | undefined;
    const tick = () => {
      const diff = Math.max(0, target.diff(dayjs(), 'second'));
      if (diff <= 0) {
        setText('');
        if (id !== undefined) {
          window.clearInterval(id);
          id = undefined;
        }
        return;
      }
      const m = Math.floor(diff / 60);
      const s = diff % 60;
      setText(`${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`);
    };
    tick();
    if (target.diff(dayjs(), 'second') > 0) {
      id = window.setInterval(tick, 1000);
    }
    return () => {
      if (id !== undefined) window.clearInterval(id);
    };
  }, [until]);
  return text;
}

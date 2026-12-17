import { useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { App, Button, Input, Modal, Space, Tag, Tooltip } from 'antd';
import { GiftOutlined, WalletOutlined } from '@ant-design/icons';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { userApi } from '@/api';
import { useAuthStore } from '@/stores/auth';
import { useSiteStore } from '@/stores/site';

// Round only for display. A USD micro-unit converted back to the site's
// currency can leave visible tails on exact-cent credits and balances.
export function money(value: number, currency: string, kind: 'balance' | 'charge' | 'rate' = 'balance') {
  const digits = kind === 'rate' ? 10 : Math.abs(value) < 0.01 ? 6 : kind === 'charge' ? 4 : 2;
  return new Intl.NumberFormat(undefined, {
    style: 'currency', currency, minimumFractionDigits: 2, maximumFractionDigits: digits,
  }).format(value);
}

export function useBalance() {
  const enabled = useSiteStore(s => s.balanceEnabled);
  const user = useAuthStore(s => s.user?.id);
  return useQuery({ queryKey: ['user', 'balance', user], queryFn: userApi.balance, enabled: enabled && !!user,
    retry: false, refetchOnWindowFocus: true, refetchInterval: 60_000 });
}

export function BalanceLink({ mobile = false, inline = false }: { mobile?: boolean; inline?: boolean }) {
  const { t } = useTranslation('common');
  const navigate = useNavigate();
  const q = useBalance();
  const unavailable = q.isError || (q.isSuccess && typeof q.data.balance !== 'number');
  const text = unavailable ? t('playground.balanceUnavailable') : q.data ?
    t('playground.balanceTag', { amount: money(q.data.balance, q.data.currency) }) : '…';
  const click = () => unavailable ? void q.refetch() : navigate('/console/balance');
  if (inline) return <Tag color={unavailable ? 'warning' : 'blue'} onClick={click} style={{ cursor: 'pointer' }}>{text}</Tag>;
  return <Tooltip title={mobile ? text : t('nav.balance')}>
    <Button size="small" type="text" icon={<WalletOutlined />} onClick={click} aria-label={text}>
      {!mobile && text}
    </Button>
  </Tooltip>;
}

export function RedeemButton() {
  const { t } = useTranslation('common');
  const { message } = App.useApp();
  const [open, setOpen] = useState(false);
  const [code, setCode] = useState('');
  const qc = useQueryClient();
  const user = useAuthStore(s => s.user?.id);
  const mutation = useMutation({
    mutationFn: userApi.redeem,
    onSuccess: async res => {
      if (useAuthStore.getState().user?.id !== user) return;
      setOpen(false);
      setCode('');
      const credited = money(res.credited, res.currency);
      if (res.balance_unavailable || typeof res.balance !== 'number') {
        message.success(t('playground.redeemSuccessUnavailable', { credited }));
      } else {
        message.success(t('playground.redeemSuccess', { credited, balance: money(res.balance, res.currency) }));
      }
      // Clear all mounted displays before retrying. Never show a previous balance as current.
      await Promise.all([qc.resetQueries({ queryKey: ['user', 'balance', user] }),
        qc.invalidateQueries({ queryKey: ['user', 'balanceHistory', user] })]);
    },
  });
  const submit = () => { if (code.trim() && !mutation.isPending) mutation.mutate(code.trim()); };
  return <>
    <Button type="primary" icon={<GiftOutlined />} onClick={() => setOpen(true)}>{t('playground.redeemBtn')}</Button>
    <Modal title={t('playground.redeemTitle')} open={open} onCancel={() => { setOpen(false); setCode(''); }} footer={null} destroyOnClose>
      <Space direction="vertical" style={{ width: '100%' }} size={12}>
        <Input autoComplete="off" placeholder={t('playground.redeemPlaceholder')} value={code}
          onChange={e => setCode(e.target.value)} onPressEnter={submit} />
        <Button type="primary" block loading={mutation.isPending} disabled={!code.trim()} onClick={submit}>{t('playground.redeemNow')}</Button>
      </Space>
    </Modal>
  </>;
}

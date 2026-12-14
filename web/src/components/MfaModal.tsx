import { useState } from 'react';
import { Alert, Button, Input, Modal, Space, Tag, Typography, message } from 'antd';
import { SafetyCertificateOutlined } from '@ant-design/icons';
import { useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { authApi } from '@/api';
import { useAuthStore } from '@/stores/auth';

interface Props {
  open: boolean;
  onClose: () => void;
}

export default function MfaModal({ open, onClose }: Props) {
  const { t } = useTranslation('common');
  const qc = useQueryClient();
  const user = useAuthStore((s) => s.user);
  const setUser = useAuthStore((s) => s.setUser);
  const setAuth = useAuthStore((s) => s.setAuth);
  const [loading, setLoading] = useState(false);
  const [setup, setSetup] = useState<{ secret: string; otpauth_uri: string } | null>(null);
  const [code, setCode] = useState('');
  const [password, setPassword] = useState('');

  const enabled = Boolean(user?.totp_enabled);

  const handleSetup = async () => {
    setLoading(true);
    try {
      const res = await authApi.setupTOTP();
      setSetup(res);
      setCode('');
    } finally {
      setLoading(false);
    }
  };

  const handleEnable = async () => {
    if (!code.trim()) return;
    setLoading(true);
    try {
      await authApi.enableTOTP(code.trim());
      if (user) setUser({ ...user, totp_enabled: true });
      void qc.invalidateQueries({ queryKey: ['auth', 'me'] });
      setSetup(null);
      setCode('');
      message.success(t('mfa.enabledSuccess'));
      onClose();
    } finally {
      setLoading(false);
    }
  };

  const handleDisable = async () => {
    if (!code.trim() && !password.trim()) {
      message.warning(t('mfa.needCodeOrPwd'));
      return;
    }
    setLoading(true);
    try {
      const res = await authApi.disableTOTP({
        code: code.trim() || undefined,
        password: password || undefined,
      });
      if (user) {
        const nextUser = { ...user, totp_enabled: false };
        if (res.token) setAuth(res.token, nextUser);
        else setUser(nextUser);
      }
      void qc.invalidateQueries({ queryKey: ['auth', 'me'] });
      setCode('');
      setPassword('');
      message.success(t('mfa.disabledSuccess'));
      onClose();
    } finally {
      setLoading(false);
    }
  };

  return (
    <Modal
      open={open}
      onCancel={() => {
        setSetup(null);
        setCode('');
        setPassword('');
        onClose();
      }}
      footer={null}
      title={
        <Space size={8}>
          <SafetyCertificateOutlined />
          <span>{t('mfa.title')}</span>
          <Tag color={enabled ? 'green' : 'default'}>{enabled ? t('mfa.enabled') : t('mfa.disabled')}</Tag>
        </Space>
      }
      destroyOnClose
    >
      {enabled ? (
        <Space direction="vertical" style={{ width: '100%' }} size={12}>
          <Alert type="success" showIcon message={t('mfa.protectedNotice')} />
          <Typography.Text type="secondary">{t('mfa.disablePrompt')}</Typography.Text>
          <Input placeholder={t('mfa.codeOptionalPlaceholder')} maxLength={6} value={code} onChange={(e) => setCode(e.target.value)} />
          <Input.Password placeholder={t('mfa.passwordPlaceholder')} value={password} onChange={(e) => setPassword(e.target.value)} />
          <Button danger block loading={loading} onClick={() => void handleDisable()}>
            {t('mfa.disableBtn')}
          </Button>
        </Space>
      ) : setup ? (
        <Space direction="vertical" style={{ width: '100%' }} size={12}>
          <Alert type="info" showIcon message={t('mfa.setupNotice')} />
          <div>
            <Typography.Text type="secondary">{t('mfa.secretLabel')}</Typography.Text>
            <Typography.Paragraph copyable className="yz-mono" style={{ marginBottom: 6 }}>
              {setup.secret}
            </Typography.Paragraph>
            <Typography.Text type="secondary">{t('mfa.uriLabel')}</Typography.Text>
            <Typography.Paragraph copyable={{ text: setup.otpauth_uri }} ellipsis className="yz-mono" style={{ marginBottom: 0 }}>
              {setup.otpauth_uri}
            </Typography.Paragraph>
          </div>
          <Input
            placeholder={t('mfa.verifyPlaceholder')}
            maxLength={6}
            value={code}
            onChange={(e) => setCode(e.target.value)}
            onPressEnter={() => void handleEnable()}
          />
          <Button type="primary" block loading={loading} disabled={code.trim().length !== 6} onClick={() => void handleEnable()}>
            {t('mfa.verifyAndEnable')}
          </Button>
        </Space>
      ) : (
        <Space direction="vertical" style={{ width: '100%' }} size={12}>
          <Typography.Paragraph type="secondary" style={{ marginBottom: 0 }}>
            {t('mfa.intro')}
          </Typography.Paragraph>
          <Button type="primary" block loading={loading} onClick={() => void handleSetup()}>
            {t('mfa.generateBtn')}
          </Button>
        </Space>
      )}
    </Modal>
  );
}

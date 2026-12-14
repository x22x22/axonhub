'use client';

import { useEffect, useState } from 'react';
import { Loader2, Plus, Save, Trash2 } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Switch } from '@/components/ui/switch';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { useSystemContext } from '../context/system-context';
import {
  useQoderGatewaySettings,
  useQoderGatewayUsage,
  useUpdateQoderGatewaySettings,
} from '../data/system';

export function QoderGatewaySettings() {
  const { t } = useTranslation();
  const { data: settings, isLoading: isLoadingSettings } = useQoderGatewaySettings();
  const { data: usage, isLoading: isLoadingUsage } = useQoderGatewayUsage();
  const updateSettings = useUpdateQoderGatewaySettings();
  const { isLoading, setIsLoading } = useSystemContext();

  const [enabled, setEnabled] = useState(false);
  const [domains, setDomains] = useState<string[]>([]);
  const [newDomain, setNewDomain] = useState('');
  const [upstream, setUpstream] = useState('');
  const [upstreamKey, setUpstreamKey] = useState('');
  const [tokenSecret, setTokenSecret] = useState('');
  const [allowOptionalPaths, setAllowOptionalPaths] = useState(false);

  useEffect(() => {
    if (!settings) {
      return;
    }

    setEnabled(settings.enabled);
    setDomains(settings.domains ?? []);
    setUpstream(settings.upstream ?? '');
    setAllowOptionalPaths(settings.allowOptionalPaths);
    // Secrets are never returned by the API; an empty input keeps the stored value.
    setUpstreamKey('');
    setTokenSecret('');
  }, [settings]);

  const addDomain = () => {
    const value = newDomain.trim().toLowerCase();
    if (!value || domains.includes(value)) {
      setNewDomain('');
      return;
    }

    setDomains([...domains, value]);
    setNewDomain('');
  };

  const removeDomain = (domain: string) => {
    setDomains(domains.filter((item) => item !== domain));
  };

  const handleSave = async () => {
    setIsLoading(true);

    try {
      await updateSettings.mutateAsync({
        enabled,
        domains,
        upstream: upstream.trim(),
        allowOptionalPaths,
        ...(upstreamKey.trim() ? { upstreamKey: upstreamKey.trim() } : {}),
        ...(tokenSecret.trim() ? { tokenSecret: tokenSecret.trim() } : {}),
      });
      setUpstreamKey('');
      setTokenSecret('');
    } finally {
      setIsLoading(false);
    }
  };

  if (isLoadingSettings) {
    return (
      <div className='flex h-32 items-center justify-center'>
        <Loader2 className='h-6 w-6 animate-spin' />
        <span className='text-muted-foreground ml-2'>{t('common.loading')}</span>
      </div>
    );
  }

  return (
    <div className='space-y-6'>
      <Card>
        <CardHeader>
          <CardTitle>{t('system.qoder.title')}</CardTitle>
          <CardDescription>{t('system.qoder.description')}</CardDescription>
        </CardHeader>
        <CardContent className='space-y-6'>
          <div className='flex items-center justify-between'>
            <div className='space-y-0.5'>
              <Label htmlFor='qoder-enabled'>{t('system.qoder.enabled.label')}</Label>
              <div className='text-muted-foreground text-sm'>{t('system.qoder.enabled.description')}</div>
            </div>
            <Switch id='qoder-enabled' checked={enabled} onCheckedChange={setEnabled} />
          </div>

          <div className='space-y-2'>
            <Label htmlFor='qoder-domain'>{t('system.qoder.domains.label')}</Label>
            <div className='text-muted-foreground text-sm'>{t('system.qoder.domains.description')}</div>
            <div className='flex max-w-md gap-2'>
              <Input
                id='qoder-domain'
                value={newDomain}
                placeholder={t('system.qoder.domains.placeholder')}
                onChange={(event) => setNewDomain(event.target.value)}
                onKeyDown={(event) => {
                  if (event.key === 'Enter') {
                    event.preventDefault();
                    addDomain();
                  }
                }}
              />
              <Button type='button' variant='outline' onClick={addDomain}>
                <Plus className='mr-2 h-4 w-4' />
                {t('system.qoder.domains.add')}
              </Button>
            </div>
            {domains.length === 0 ? (
              <p className='text-muted-foreground text-sm'>{t('system.qoder.domains.empty')}</p>
            ) : (
              <div className='max-w-md space-y-2'>
                {domains.map((domain) => (
                  <div key={domain} className='flex items-center justify-between rounded-lg border px-3 py-2'>
                    <span className='font-mono text-sm break-all'>{domain}</span>
                    <Button
                      type='button'
                      variant='ghost'
                      size='sm'
                      className='hover:text-destructive h-8 w-8 p-0'
                      onClick={() => removeDomain(domain)}
                    >
                      <Trash2 className='h-4 w-4' />
                    </Button>
                  </div>
                ))}
              </div>
            )}
          </div>

          <div className='space-y-2'>
            <Label htmlFor='qoder-upstream'>{t('system.qoder.upstream.label')}</Label>
            <div className='max-w-md'>
              <Input
                id='qoder-upstream'
                value={upstream}
                placeholder={t('system.qoder.upstream.placeholder')}
                onChange={(event) => setUpstream(event.target.value)}
              />
            </div>
            <div className='text-muted-foreground text-sm'>{t('system.qoder.upstream.description')}</div>
          </div>

          <div className='space-y-2'>
            <Label htmlFor='qoder-upstream-key'>{t('system.qoder.upstreamKey.label')}</Label>
            <div className='max-w-md'>
              <Input
                id='qoder-upstream-key'
                type='password'
                value={upstreamKey}
                placeholder={
                  settings?.hasUpstreamKey
                    ? t('system.qoder.upstreamKey.configuredPlaceholder')
                    : t('system.qoder.upstreamKey.placeholder')
                }
                onChange={(event) => setUpstreamKey(event.target.value)}
              />
            </div>
            <div className='text-muted-foreground text-sm'>{t('system.qoder.upstreamKey.description')}</div>
          </div>

          <div className='space-y-2'>
            <Label htmlFor='qoder-token-secret'>{t('system.qoder.tokenSecret.label')}</Label>
            <div className='max-w-md'>
              <Input
                id='qoder-token-secret'
                type='password'
                value={tokenSecret}
                placeholder={
                  settings?.hasTokenSecret
                    ? t('system.qoder.tokenSecret.configuredPlaceholder')
                    : t('system.qoder.tokenSecret.placeholder')
                }
                onChange={(event) => setTokenSecret(event.target.value)}
              />
            </div>
            <div className='text-muted-foreground text-sm'>{t('system.qoder.tokenSecret.description')}</div>
          </div>

          <div className='flex items-center justify-between'>
            <div className='space-y-0.5'>
              <Label htmlFor='qoder-optional-paths'>{t('system.qoder.allowOptionalPaths.label')}</Label>
              <div className='text-muted-foreground text-sm'>{t('system.qoder.allowOptionalPaths.description')}</div>
            </div>
            <Switch id='qoder-optional-paths' checked={allowOptionalPaths} onCheckedChange={setAllowOptionalPaths} />
          </div>

          <div className='text-muted-foreground text-sm'>{t('system.qoder.usageHint')}</div>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>{t('system.qoder.usage.title')}</CardTitle>
          <CardDescription>{t('system.qoder.usage.description')}</CardDescription>
        </CardHeader>
        <CardContent>
          {isLoadingUsage ? (
            <div className='flex h-24 items-center justify-center'>
              <Loader2 className='h-6 w-6 animate-spin' />
            </div>
          ) : !usage || usage.length === 0 ? (
            <p className='text-muted-foreground text-sm'>{t('system.qoder.usage.empty')}</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('system.qoder.usage.columns.apiKey')}</TableHead>
                  <TableHead className='text-right'>{t('system.qoder.usage.columns.requests')}</TableHead>
                  <TableHead className='text-right'>{t('system.qoder.usage.columns.inputTokens')}</TableHead>
                  <TableHead className='text-right'>{t('system.qoder.usage.columns.outputTokens')}</TableHead>
                  <TableHead className='text-right'>{t('system.qoder.usage.columns.cachedTokens')}</TableHead>
                  <TableHead className='text-right'>{t('system.qoder.usage.columns.reasoningTokens')}</TableHead>
                  <TableHead className='text-right'>{t('system.qoder.usage.columns.totalTokens')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {usage.map((stat) => (
                  <TableRow key={stat.apiKeyId}>
                    <TableCell className='font-medium'>{stat.apiKeyName || `#${stat.apiKeyId}`}</TableCell>
                    <TableCell className='text-right'>{stat.requests}</TableCell>
                    <TableCell className='text-right'>{stat.inputTokens}</TableCell>
                    <TableCell className='text-right'>{stat.outputTokens}</TableCell>
                    <TableCell className='text-right'>{stat.cachedTokens}</TableCell>
                    <TableCell className='text-right'>{stat.reasoningTokens}</TableCell>
                    <TableCell className='text-right'>{stat.totalTokens}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      <div className='flex justify-end'>
        <Button onClick={handleSave} disabled={isLoading || updateSettings.isPending} className='min-w-[100px]'>
          {isLoading || updateSettings.isPending ? (
            <>
              <Loader2 className='mr-2 h-4 w-4 animate-spin' />
              {t('system.buttons.saving')}
            </>
          ) : (
            <>
              <Save className='mr-2 h-4 w-4' />
              {t('system.buttons.save')}
            </>
          )}
        </Button>
      </div>
    </div>
  );
}

import { ArrowRight, Zap } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';

interface TierEvidence {
  requestedServiceTier?: string | null;
  reportedServiceTier?: string | null;
}

function isAccelerated(tier?: string | null) {
  return tier === 'fast' || tier === 'ultrafast';
}

export function ExecutionSpeed({ execution, latest = false }: { execution?: TierEvidence | null; latest?: boolean }) {
  const { t } = useTranslation();
  const requested = execution?.requestedServiceTier;
  const reported = execution?.reportedServiceTier;
  if (!isAccelerated(requested) && !isAccelerated(reported)) return null;

  const label = (tier?: string | null) => t(`requests.speed.${tier || 'unknown'}`);
  const description = t(latest ? 'requests.speed.latestEvidence' : 'requests.speed.evidence', {
    requested: label(requested),
    reported: label(reported),
  });
  const symbol = (tier: string, confirmed: boolean) =>
    isAccelerated(tier) ? (
      <Zap
        aria-hidden='true'
        className={cn(
          'size-3.5 shrink-0',
          tier === 'fast' ? 'text-amber-700 dark:text-amber-400' : 'text-violet-600 dark:text-violet-400',
          confirmed && 'fill-current'
        )}
      />
    ) : (
      <span className='text-muted-foreground text-[10px]'>{label(tier)}</span>
    );

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          role='img'
          tabIndex={0}
          data-testid='execution-speed'
          aria-label={description}
          className='inline-flex h-5 shrink-0 cursor-help items-center gap-0.5 rounded-sm focus-visible:outline-ring focus-visible:outline-2'
        >
          {requested && requested !== reported && symbol(requested, false)}
          {requested && reported && requested !== reported && <ArrowRight aria-hidden='true' className='text-muted-foreground size-3' />}
          {reported && symbol(reported, true)}
        </span>
      </TooltipTrigger>
      <TooltipContent>{description}</TooltipContent>
    </Tooltip>
  );
}

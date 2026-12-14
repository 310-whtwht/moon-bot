import gzip, csv, math, datetime as dt
from zoneinfo import ZoneInfo
from collections import defaultdict

# load bars: time UTC -> mid open
bars={}
with open(__import__('sys').argv[1] if len(__import__('sys').argv)>1 else 'research/lab/.cache/USD_JPY_5m.csv') as f:
    r=csv.DictReader(f)
    for row in r:
        t=dt.datetime.fromisoformat(row['time'].replace('Z','+00:00'))
        bars[t]=(float(row['bid_open'])+float(row['ask_open']))/2
times=sorted(bars)
print('bars',len(bars),'range',times[0],times[-1])

def easter(y):
    a=y%19;b=y//100;c=y%100;d=b//4;e=b%4;f=(b+8)//25;g=(b-f+1)//3
    h=(19*a+b-d-g+15)%30;i=c//4;k=c%4;l=(32+2*e+2*i-h-k)%7
    m=(a+11*h+22*l)//451;mo=(h+l-7*m+114)//31;da=((h+l-7*m+114)%31)+1
    return dt.date(y,mo,da)

def target_holiday(d):
    if d.weekday()>=5: return True
    e=easter(d.year)
    hol={dt.date(d.year,1,1),e-dt.timedelta(2),e+dt.timedelta(1),
         dt.date(d.year,5,1),dt.date(d.year,12,25),dt.date(d.year,12,26)}
    return d in hol

def nth_weekday(y,m,wd,n):
    d=dt.date(y,m,1); off=(wd-d.weekday())%7
    return d+dt.timedelta(off+7*(n-1))
def last_weekday(y,m,wd):
    d=dt.date(y+ (m==12), m%12+1,1)-dt.timedelta(1)
    return d-dt.timedelta((d.weekday()-wd)%7)

def uk_holiday(d):
    if d.weekday()>=5: return True
    e=easter(d.year); y=d.year
    hol={dt.date(y,1,1),e-dt.timedelta(2),e+dt.timedelta(1),
         nth_weekday(y,5,0,1),last_weekday(y,5,0),last_weekday(y,8,0),
         dt.date(y,12,25),dt.date(y,12,26)}
    # substitute days: if Jan1/Dec25/Dec26 falls Sat/Sun, following Mon/Tue
    for base in [dt.date(y,1,1),dt.date(y,12,25),dt.date(y,12,26)]:
        if base.weekday()==5: hol.add(base+dt.timedelta(2))
        if base.weekday()==6: hol.add(base+dt.timedelta(1))
        # Dec 25 Sun -> Tue 27 substitute (Mon 26 is Boxing Day itself)
        if base==dt.date(y,12,25) and base.weekday()==6: hol.add(dt.date(y,12,27))
    if d==dt.date(2023,5,8): return True  # coronation bank holiday (England)
    return d in hol

BER=ZoneInfo('Europe/Berlin'); LON=ZoneInfo('Europe/London')
start=dt.date(2023,10,30); end=dt.date(2026,10,22)
events=[]  # (fix, local_date, T_utc, sign, month_end)
missing=defaultdict(int); total=defaultdict(int)
d=start
while d<=end:
    # ECB
    if not target_holiday(d):
        total['ecb']+=1
        T=dt.datetime(d.year,d.month,d.day,14,10,tzinfo=BER).astimezone(dt.timezone.utc)
        events.append(('ecb',d,T,-1,False))
    # London
    if not uk_holiday(d):
        total['london']+=1
        T=dt.datetime(d.year,d.month,d.day,16,0,tzinfo=LON).astimezone(dt.timezone.utc)
        # month-end: next London business day is in next month
        nd=d+dt.timedelta(1)
        while uk_holiday(nd): nd+=dt.timedelta(1)
        me = nd.month!=d.month
        events.append(('london',d,T,+1,me))
    d+=dt.timedelta(1)

rows=[]
for fix,ld,T,sign,me in events:
    T60=T+dt.timedelta(minutes=60)
    if T in bars and T60 in bars:
        r=sign*(bars[T60]/bars[T]-1)*10000
        rows.append(dict(fix=fix,date=ld,T=T,r=r,me=me))
    else:
        missing[fix]+=1

def stats(rs,label):
    n=len(rs)
    if n==0: print(label,'n=0'); return
    m=sum(rs)/n
    sd=math.sqrt(sum((x-m)**2 for x in rs)/(n-1)) if n>1 else 0
    t=m/(sd/math.sqrt(n)) if sd else 0
    print(f"{label}: n={n} mean={m:+.3f}bp sd={sd:.2f} t={t:+.2f} win%={100*sum(1 for x in rs if x>0)/n:.1f}")
    return m,t

print('total events',dict(total),'missing',dict(missing))
for fix in ['ecb','london']:
    rs=[x['r'] for x in rows if x['fix']==fix]
    stats(rs,fix)
    h=len(rs)//2
    stats(rs[:h],fix+' first-half'); stats(rs[h:],fix+' second-half')
    for y in sorted(set(x['date'].year for x in rows if x['fix']==fix)):
        stats([x['r'] for x in rows if x['fix']==fix and x['date'].year==y],f'{fix} {y}')

pool=sorted(rows,key=lambda x:x['T'])
rs=[x['r'] for x in pool]
stats(rs,'POOL')
h=len(rs)//2
stats(rs[:h],'POOL first-half'); stats(rs[h:],'POOL second-half')
print('pool split date',pool[h]['date'])
for y in sorted(set(x['date'].year for x in pool)):
    stats([x['r'] for x in pool if x['date'].year==y],f'POOL {y}')

# cluster-robust t by local date (ECB+london same local date cluster approx: use T date UTC)
by=defaultdict(list)
for x in pool: by[x['T'].date()].append(x['r'])
n=len(rs); m=sum(rs)/n
meat=sum((sum(v)-len(v)*m)**2 for v in by.values())
var=meat/(n*n)  # approx cluster variance of mean
print(f"POOL cluster-robust (by UTC date, {len(by)} clusters): t={m/math.sqrt(var):+.2f}")

# month-end interaction (london)
me=[x['r'] for x in rows if x['fix']=='london' and x['me']]
nm=[x['r'] for x in rows if x['fix']=='london' and not x['me']]
stats(me,'london month-end'); stats(nm,'london non-month-end')

# comparator: T+3h same-sign 60m return
comp=[]
for fix,ld,T,sign,me_ in events:
    a=T+dt.timedelta(hours=3); b=a+dt.timedelta(minutes=60)
    if a in bars and b in bars:
        comp.append((fix,sign*(bars[b]/bars[a]-1)*10000))
stats([r for _,r in comp],'COMPARATOR T+3h pool')
for fix in ['ecb','london']:
    stats([r for f,r in comp if f==fix],'COMPARATOR '+fix)

# sensitivity: exclude Dec25-Jan1 window & JP holidays? card: JP holidays included; just report Dec/Jan exclusion sensitivity
rs2=[x['r'] for x in pool if not (x['date'].month==12 and x['date'].day>=24) and not (x['date'].month==1 and x['date'].day<=3)]
stats(rs2,'POOL excl Dec24-Jan3 (sensitivity)')

# spread at T and T+60 from 5m bar bid/ask open (retrospective cache)
spr={}
with open(__import__('sys').argv[1] if len(__import__('sys').argv)>1 else 'research/lab/.cache/USD_JPY_5m.csv') as f:
    r=csv.DictReader(f)
    for row in r:
        t=dt.datetime.fromisoformat(row['time'].replace('Z','+00:00'))
        bid=float(row['bid_open']); ask=float(row['ask_open'])
        spr[t]=(ask-bid)/((ask+bid)/2)*10000
import statistics as st
for fix in ['ecb','london']:
    for off in [0,60]:
        vals=[spr[x['T']+dt.timedelta(minutes=off)] for x in rows if x['fix']==fix and x['T']+dt.timedelta(minutes=off) in spr]
        print(f"spread {fix} T+{off}: n={len(vals)} median={st.median(vals):.3f}bp mean={sum(vals)/len(vals):.3f}bp p90={sorted(vals)[int(len(vals)*0.9)]:.3f}bp")

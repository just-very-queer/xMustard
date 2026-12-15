public class Sample
{
    // cx cyclo=1 cog=0 nest=0
    public int Plain(int a)
    {
        return a + 1;
    }

    // cx cyclo=4 cog=6 nest=3
    public int Nested(int[] xs)
    {
        var n = 0;
        foreach (var x in xs)
        {
            if (x > 0)
            {
                for (var i = 0; i < x; i++)
                {
                    n += i;
                }
            }
        }
        return n;
    }

    // cx cyclo=4 cog=4 nest=1
    public string Grade(int n)
    {
        if (n > 90)
        {
            return "a";
        }
        else if (n > 80)
        {
            return "b";
        }
        else if (n > 70)
        {
            return "c";
        }
        else
        {
            return "d";
        }
    }

    // cx cyclo=5 cog=4 nest=1
    public bool Logic(bool a, bool b, bool c, bool d)
    {
        if (a && b || c && d)
        {
            return true;
        }
        return false;
    }

    // cx cyclo=3 cog=1 nest=1
    public string Kind(int n)
    {
        switch (n)
        {
            case 1:
                return "one";
            case 2:
                return "two";
            default:
                return "many";
        }
    }

    // cx cyclo=2 cog=2 nest=1
    public int Fact(int n)
    {
        if (n <= 1)
        {
            return 1;
        }
        return n * Fact(n - 1);
    }

    // cx cyclo=3 cog=3 nest=2
    public int Safe(System.Func<int> f)
    {
        try
        {
            return f();
        }
        catch (System.Exception e)
        {
            return e.Message == null ? 1 : 0;
        }
    }

    // cx cyclo=3 cog=1 nest=1
    public string Sign(int n)
    {
        return n switch
        {
            < 0 => "neg",
            0 => "zero",
            _ => "pos",
        };
    }
}

public interface IShape
{
    double Area();
}
